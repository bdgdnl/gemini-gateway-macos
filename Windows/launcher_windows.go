package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type clientKind string

const (
	desktop clientKind = "Desktop"
	ide     clientKind = "IDE"
)

func (kind clientKind) scheme() string {
	if kind == ide {
		return "antigravity-ide"
	}
	return "antigravity"
}

type clientProcess struct {
	PID     uint32
	Started int64
	Exe     string
}

type session struct {
	Endpoint string
	Route    string
	Patch    bool
	Resume   bool
	Sources  map[clientKind]string
	Clients  map[clientKind]clientProcess
}

type appState struct {
	root    string
	saved   session
	gateway *gateway
	log     func(string)
}

func newAppState(root string, log func(string)) *appState {
	state := &appState{root: root, log: log}
	if readJSON(state.sessionPath(), &state.saved) != nil {
		state.saved = session{Route: "socks5://127.0.0.1:10808", Patch: true}
	}
	if state.saved.Sources == nil {
		state.saved.Sources = make(map[clientKind]string)
	}
	if state.saved.Clients == nil {
		state.saved.Clients = make(map[clientKind]clientProcess)
	}
	return state
}

func (a *appState) sessionPath() string { return filepath.Join(a.root, "session.json") }

func (a *appState) profile(kind clientKind) string {
	return filepath.Join(a.root, string(kind)+" Profile")
}

func (a *appState) apply(r route, patch bool) error {
	if r.iface != "" {
		if _, err := vpnControl(r.iface); err != nil {
			return err
		}
	}
	if a.gateway != nil && a.gateway.current().value == r.value && a.gateway.current().patch == patch {
		return nil
	}
	g := a.gateway
	if g == nil {
		var err error
		g, err = startGateway(a.saved.Endpoint, googleAPI, r, patch, a.log)
		if err != nil {
			return err
		}
	}
	updated := a.saved
	updated.Endpoint, updated.Route, updated.Patch, updated.Resume = g.endpoint, r.value, patch, true
	if err := saveJSON(a.sessionPath(), updated); err != nil {
		if a.gateway == nil {
			g.stop()
		}
		return err
	}
	if a.gateway != nil {
		g.apply(r, patch)
	}
	a.gateway = g
	a.saved = updated
	return nil
}

func (a *appState) resume() error {
	// Recover the association snapshot before starting or re-claiming protocols.
	if err := a.restoreLogin(); err != nil {
		a.log(err.Error())
	}
	if !a.saved.Resume {
		return nil
	}
	running := false
	for kind, process := range a.saved.Clients {
		if process.alive() {
			running = true
		} else {
			delete(a.saved.Clients, kind)
		}
	}
	if !running {
		return nil
	}
	r, err := parseRoute(a.saved.Route)
	if err != nil {
		return err
	}
	if err := a.apply(r, a.saved.Patch); err != nil {
		return err
	}
	for kind := range a.saved.Clients {
		if err := a.captureLogin(kind); err == nil {
			if err := a.claimLogin(kind); err != nil {
				a.log(err.Error())
			}
		} else {
			a.log(err.Error())
		}
	}
	a.log("Соединение открытого клиента восстановлено.")
	return nil
}

func (a *appState) stop(explicit bool) error {
	if explicit {
		updated := a.saved
		updated.Resume = false
		if err := saveJSON(a.sessionPath(), updated); err != nil {
			return err
		}
		a.saved = updated
	}
	if a.gateway != nil {
		a.gateway.stop()
		a.gateway = nil
	}
	return a.restoreLogin()
}

func (kind clientKind) validSource(path string) bool {
	if !filepath.IsAbs(path) || !regularFile(path) || !strings.EqualFold(filepath.Ext(path), ".exe") {
		return false
	}
	base := filepath.Dir(path)
	if kind == desktop {
		return regularFile(filepath.Join(base, "resources", "app.asar"))
	}
	return regularFile(filepath.Join(base, "resources", "app", "product.json"))
}

func (a *appState) findClient(kind clientKind) string {
	if path := a.saved.Sources[kind]; kind.validSource(path) && !under(path, a.root) {
		return path
	}
	name := "Antigravity"
	exeNames := []string{"Antigravity.exe"}
	if kind == ide {
		name = "Antigravity IDE"
		exeNames = []string{"Antigravity IDE.exe", "Antigravity.exe"}
	}
	cmd, err := readRegistry(syscall.HKEY_CLASSES_ROOT, kind.scheme()+`\shell\open\command`, "")
	if err == nil {
		value := strings.TrimSpace(expandRegistry(cmd))
		var exe string
		if strings.HasPrefix(value, "\"") {
			exe, _, _ = strings.Cut(value[1:], "\"")
		} else {
			end := strings.Index(strings.ToLower(value), ".exe")
			if end >= 0 {
				exe = value[:end+4]
			}
		}
		if kind.validSource(exe) && !under(exe, a.root) {
			return exe
		}
	}
	for _, base := range []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"), os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramW6432"),
		os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"),
	} {
		if !filepath.IsAbs(base) {
			continue
		}
		for _, exe := range exeNames {
			if path := filepath.Join(base, name, exe); kind.validSource(path) {
				return path
			}
		}
	}
	return ""
}

func makeIDEProfile(profile, endpoint, proxy string) error {
	settings := filepath.Join(profile, "User", "settings.json")
	values := make(map[string]json.RawMessage)
	if err := readJSON(settings, &values); err != nil && !os.IsNotExist(err) || values == nil {
		return errors.New("Исправьте JSON в настройках отдельного IDE-профиля (User\\settings.json).")
	}
	values["jetski.cloudCodeUrl"], _ = json.Marshal(endpoint)
	values["http.proxy"], _ = json.Marshal(proxy)
	values["http.proxyStrictSSL"] = json.RawMessage("true")
	return saveJSON(settings, values)
}

func clientEnvironment(endpoint, proxy string) []string {
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		switch key = strings.ToUpper(key); key {
		case "NODE_OPTIONS", "NODE_PATH", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "AG_LS_PROXY", "NO_PROXY", "CLOUD_CODE_URL":
			continue
		}
		if !strings.HasPrefix(key, "ELECTRON_") && !strings.HasPrefix(key, "VSCODE_") {
			env = append(env, item)
		}
	}
	return append(env, "HTTP_PROXY="+proxy, "HTTPS_PROXY="+proxy, "ALL_PROXY="+proxy,
		"AG_LS_PROXY="+proxy, "CLOUD_CODE_URL="+endpoint, "NO_PROXY=localhost,127.0.0.1,::1")
}

func (a *appState) launch(kind clientKind, source string, r route, patch bool) error {
	if a.gateway != nil {
		current := a.gateway.current()
		if current.value != r.value || current.patch != patch {
			return errors.New("Сначала нажмите «Применить маршрут».")
		}
	}
	if err := a.apply(r, patch); err != nil {
		return err
	}
	if old := a.saved.Clients[kind]; old.alive() {
		a.log(kind.String() + " уже открыт в профиле Gateway.")
		return a.claimLogin(kind)
	}

	if !kind.validSource(source) {
		return errors.New("Укажите exe из установленного Antigravity.")
	}
	if err := validateWindowsExe(source); err != nil {
		return err
	}
	profile := a.profile(kind)
	if err := os.MkdirAll(profile, 0700); err != nil {
		return err
	}
	client := source
	var err error
	if kind == desktop {
		client, err = prepareDesktop(a.root, source, a.gateway.endpoint, a.log)
	} else {
		err = makeIDEProfile(profile, a.gateway.endpoint, a.gateway.proxy)
	}
	if err != nil {
		return err
	}
	if err := a.captureLogin(kind); err != nil {
		return err
	}
	args := []string{"--user-data-dir=" + profile, "--proxy-server=" + a.gateway.proxy,
		"--proxy-bypass-list=<local>;localhost;127.0.0.1;::1"}
	cmd := exec.Command(client, args...)
	cmd.Dir = filepath.Dir(client)
	cmd.Env = clientEnvironment(a.gateway.endpoint, a.gateway.proxy)
	if err := cmd.Start(); err != nil {
		return err
	}
	stamp, err := processStamp(uint32(cmd.Process.Pid))
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if err != nil {
		return errors.New("Не удалось проверить запуск Antigravity.")
	}
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s завершился при запуске (%v).", kind, err)
		}
		return fmt.Errorf("%s завершился при запуске. Закройте уже открытое окно этого профиля и повторите.", kind)
	case <-time.After(1500 * time.Millisecond):
	}
	a.saved.Sources[kind] = source
	a.saved.Clients[kind] = clientProcess{uint32(cmd.Process.Pid), stamp, client}
	if err := saveJSON(a.sessionPath(), a.saved); err != nil {
		return err
	}
	if err := a.claimLogin(kind); err != nil {
		a.log(err.Error())
	}
	a.log(kind.String() + " запущен в отдельном профиле. При первом запуске войдите в Google.")
	return nil
}

func (kind clientKind) String() string { return string(kind) }

func processStamp(pid uint32) (int64, error) {
	const queryLimitedInformation = 0x1000
	handle, err := syscall.OpenProcess(queryLimitedInformation, false, pid)
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(handle)
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	var code uint32
	if syscall.GetExitCodeProcess(handle, &code) != nil || code != 259 {
		return 0, errors.New("Процесс завершился.")
	}
	return int64(creation.HighDateTime)<<32 | int64(creation.LowDateTime), nil
}

func (p clientProcess) alive() bool {
	if p.PID == 0 || p.Exe == "" {
		return false
	}
	started, err := processStamp(p.PID)
	return err == nil && started == p.Started
}

type loginBackup struct {
	Command     registryValue
	Protocol    registryValue
	Description registryValue
	MissingKeys []string
	Handler     string
}

func loginKey(kind clientKind) string { return `Software\Classes\` + kind.scheme() }

func (a *appState) loginFile(kind clientKind) string {
	return filepath.Join(a.root, "login-"+kind.scheme()+".json")
}

func (a *appState) captureLogin(kind clientKind) error {
	file := a.loginFile(kind)
	if regularFile(file) {
		return nil
	}
	key := loginKey(kind)
	backup := loginBackup{}
	var err error
	for _, path := range []string{
		key + `\shell\open\command`, key + `\shell\open`, key + `\shell`, key,
	} {
		exists, err := registryKeyExists(path)
		if err != nil {
			return err
		}
		if !exists {
			backup.MissingKeys = append(backup.MissingKeys, path)
		}
	}
	backup.Description, err = readRegistry(syscall.HKEY_CURRENT_USER, key, "")
	if err != nil && !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return err
	}
	backup.Command, err = readRegistry(syscall.HKEY_CURRENT_USER, key+`\shell\open\command`, "")
	if err != nil && !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return err
	}
	backup.Protocol, err = readRegistry(syscall.HKEY_CURRENT_USER, key, "URL Protocol")
	if err != nil && !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	backup.Handler = "\"" + exe + "\" --callback \"%1\""
	return saveJSON(file, backup)
}

func (a *appState) claimLogin(kind clientKind) error {
	if err := a.captureLogin(kind); err != nil {
		return err
	}
	var saved loginBackup
	if err := readJSON(a.loginFile(kind), &saved); err != nil {
		return err
	}
	if choice, err := readRegistry(syscall.HKEY_CURRENT_USER,
		`Software\Microsoft\Windows\Shell\Associations\UrlAssociations\`+kind.scheme()+`\UserChoice`, "ProgId"); err == nil &&
		!strings.EqualFold(choice.Text, kind.scheme()) {
		return errors.New("Для ссылки входа Windows выбрала другое приложение. Используйте «Передать ссылку входа».")
	}
	key := loginKey(kind)
	if err := putRegistry(key+`\shell\open\command`, "", registryValue{syscall.REG_SZ, saved.Handler}); err != nil {
		return err
	}
	if err := putRegistry(key, "URL Protocol", registryValue{Type: syscall.REG_SZ}); err != nil {
		return err
	}
	notifyAssociations()
	return nil
}

func notifyAssociations() {
	shell32.NewProc("SHChangeNotify").Call(0x08000000, 0, 0, 0) // SHCNE_ASSOCCHANGED
}

func (a *appState) restoreLogin() error {
	var failures []error
	for _, kind := range []clientKind{desktop, ide} {
		file, key := a.loginFile(kind), loginKey(kind)
		var saved loginBackup
		if err := readJSON(file, &saved); err != nil {
			if !os.IsNotExist(err) {
				failures = append(failures, err)
			}
			continue
		}
		current, err := readRegistry(syscall.HKEY_CURRENT_USER, key+`\shell\open\command`, "")
		privateDesktop := strings.ToLower(filepath.Join(a.root, "Desktop")) + string(filepath.Separator)
		ownsCommand := current.Text == saved.Handler || (kind == desktop &&
			strings.HasPrefix(strings.ToLower(strings.TrimPrefix(current.Text, "\"")), privateDesktop))
		if err == nil && ownsCommand {
			if err := putRegistry(key, "URL Protocol", saved.Protocol); err != nil {
				failures = append(failures, err)
				continue
			}
			// Electron registers a description when its private copy starts.
			// Restore it only if this invocation had to create the class key.
			if len(saved.MissingKeys) > 0 && saved.MissingKeys[len(saved.MissingKeys)-1] == key {
				if err := putRegistry(key, "", saved.Description); err != nil {
					failures = append(failures, err)
					continue
				}
			}
			if err := putRegistry(key+`\shell\open\command`, "", saved.Command); err != nil {
				failures = append(failures, err)
				continue
			}
			for _, path := range saved.MissingKeys {
				if path == key || path == key+`\shell` || path == key+`\shell\open` || path == key+`\shell\open\command` {
					if err := removeEmptyRegistryKey(path); err != nil {
						failures = append(failures, err)
					}
				}
			}
			notifyAssociations()
		} else if err != nil && !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			failures = append(failures, err)
			continue
		}
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (a *appState) forwardLogin(raw string) error {
	kind := desktop
	u, err := url.Parse(raw)
	if err != nil || !strings.HasPrefix(raw, u.Scheme+"://") || u.Host == "" ||
		len(raw) > 16000 || strings.ContainsAny(raw, "\"\r\n\x00") {
		return errors.New("Нужна полная ссылка авторизации Antigravity.")
	}
	switch u.Scheme {
	case desktop.scheme():
	case ide.scheme():
		kind = ide
	default:
		return errors.New("Нужна ссылка antigravity:// или antigravity-ide://.")
	}
	p := a.saved.Clients[kind]
	if !a.saved.Resume || !p.alive() || addressPattern.FindStringSubmatch(a.saved.Endpoint) == nil {
		return errors.New("Сначала откройте нужный клиент через Gateway и повторите вход.")
	}
	httpClient := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	defer httpClient.CloseIdleConnections()
	resp, err := httpClient.Get(a.saved.Endpoint + "/health")
	if err != nil {
		return errors.New("Шлюз остановлен. Откройте клиент из Gateway и повторите вход.")
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("Не удалось проверить состояние шлюза.")
	}
	args := []string{"--user-data-dir=" + a.profile(kind)}
	if kind == ide {
		args = append(args, "--open-url")
	}
	cmd := exec.Command(p.Exe, append(args, raw)...)
	cmd.Dir = filepath.Dir(p.Exe)
	proxy, _, _ := strings.Cut(strings.TrimPrefix(a.saved.Endpoint, "http://"), "/")
	cmd.Env = clientEnvironment(a.saved.Endpoint, "http://"+proxy)
	if err := cmd.Start(); err != nil {
		return errors.New("Не удалось передать ссылку. Повторите вход в Antigravity.")
	}
	go cmd.Wait()
	return nil
}

func installMutex() (syscall.Handle, bool, error) {
	name := wide(`Local\GeminiGateway.Win64`)
	value, _, err := kernel32.NewProc("CreateMutexW").Call(0, 0, uintptr(unsafe.Pointer(name)))
	if value == 0 {
		return 0, false, err
	}
	return syscall.Handle(value), !errors.Is(err, syscall.Errno(183)), nil
}
