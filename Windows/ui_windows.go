package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	windowClass = "GeminiGatewayMainWindow"
	appIconID   = 1 // RT_GROUP_ICON in winres/winres.json
	wmWork      = 0x8001
	wmTray      = 0x8002
	idMode      = 100
	idFind      = 101
	idProbe     = 102
	idApply     = 103
	idDesktop   = 104
	idIDE       = 105
	idStop      = 106
	idExit      = 107
	idOpenVPN   = 108
	idStartVPN  = 109
	idStopVPN   = 110
	idLogin     = 111
)

var (
	gdi32          = syscall.NewLazyDLL("gdi32.dll")
	comdlg32       = syscall.NewLazyDLL("comdlg32.dll")
	ui             *gatewayWindow
	windowCallback = syscall.NewCallback(windowProc)
	createWindow   = user32.NewProc("CreateWindowExW")
	defWindow      = user32.NewProc("DefWindowProcW")
	postMessage    = user32.NewProc("PostMessageW")
	sendMessage    = user32.NewProc("SendMessageW")
	showWindow     = user32.NewProc("ShowWindow")
	setWindowText  = user32.NewProc("SetWindowTextW")
	enableWindow   = user32.NewProc("EnableWindow")
)

type winPoint struct{ x, y int32 }

type winMessage struct {
	window         uintptr
	message        uint32
	wParam, lParam uintptr
	time           uint32
	point          winPoint
	private        uint32
}

type winClass struct {
	size, style                        uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
	smallIcon                          uintptr
}

type notifyIcon struct {
	size               uint32
	window             uintptr
	id, flags, message uint32
	icon               uintptr
	tip                [128]uint16
	state, mask        uint32
	info               [256]uint16
	version            uint32
	title              [64]uint16
	infoFlags          uint32
	guid               [16]byte
	balloon            uintptr
}

type gatewayWindow struct {
	handle, instance, font, heading   uintptr
	mode, proxy, profile, hint, patch uintptr
	status, logView                   uintptr
	buttons, vpnButtons               []uintptr
	awgNames                          []string

	logs           []string
	state          *appState
	busy, tray     bool
	dpi            uintptr
	icon           notifyIcon
	taskbarMessage uintptr
	queueMu        sync.Mutex
	pending        []func()
}

func alert(window uintptr, title, text string, flags uintptr) uintptr {
	answer, _, _ := user32.NewProc("MessageBoxW").Call(window, uintptr(unsafe.Pointer(wide(text))),
		uintptr(unsafe.Pointer(wide(title))), flags)
	return answer
}

func (w *gatewayWindow) scale(n uintptr) uintptr { return (n*w.dpi + 48) / 96 }

func (w *gatewayWindow) enqueue(work func()) {
	w.queueMu.Lock()
	w.pending = append(w.pending, work)
	w.queueMu.Unlock()
	postMessage.Call(w.handle, wmWork, 0, 0)
}

func (w *gatewayWindow) drain() {
	w.queueMu.Lock()
	items := w.pending
	w.pending = nil
	w.queueMu.Unlock()
	for _, work := range items {
		work()
	}
}

func (w *gatewayWindow) log(text string) {
	line := time.Now().Format("15:04:05") + "  " + text
	w.enqueue(func() {
		if len(w.logs) >= 100 {
			w.logs = w.logs[len(w.logs)-75:]
		}
		w.logs = append(w.logs, line)
		setText(w.logView, strings.Join(w.logs, "\r\n")+"\r\n")
		sendMessage.Call(w.logView, 0x00b1, ^uintptr(0), ^uintptr(0)) // EM_SETSEL
		sendMessage.Call(w.logView, 0x00b7, 0, 0)                     // EM_SCROLLCARET
	})
}

func setText(handle uintptr, text string) {
	setWindowText.Call(handle, uintptr(unsafe.Pointer(wide(text))))
}

func getText(handle uintptr) string {
	length, _, _ := user32.NewProc("GetWindowTextLengthW").Call(handle)
	if length == 0 || length > 32000 {
		return ""
	}
	buffer := make([]uint16, length+1)
	user32.NewProc("GetWindowTextW").Call(handle, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	return syscall.UTF16ToString(buffer)
}

func (w *gatewayWindow) control(class, label string, id, x, y, width, height, style, extended uintptr) uintptr {
	const childVisible = 0x50000000
	handle, _, _ := createWindow.Call(extended, uintptr(unsafe.Pointer(wide(class))), uintptr(unsafe.Pointer(wide(label))),
		childVisible|style, w.scale(x), w.scale(y), w.scale(width), w.scale(height), w.handle, id, w.instance, 0)
	sendMessage.Call(handle, 0x30, w.font, 1) // WM_SETFONT
	return handle
}

func (w *gatewayWindow) button(label string, id, x, y, width uintptr) uintptr {
	control := w.control("BUTTON", label, id, x, y, width, 29, 0x00010000, 0)
	w.buttons = append(w.buttons, control)
	return control
}

func addCombo(handle uintptr, text string) {
	sendMessage.Call(handle, 0x0143, 0, uintptr(unsafe.Pointer(wide(text)))) // CB_ADDSTRING
}

func comboIndex(handle uintptr) uintptr {
	index, _, _ := sendMessage.Call(handle, 0x0147, 0, 0)
	return index
}

func (w *gatewayWindow) setMode(index uintptr) {
	sendMessage.Call(w.mode, 0x014e, index, 0)
	w.modeChanged()
}

func (w *gatewayWindow) refreshProfiles(selected string) {
	w.awgNames = amneziaProfiles()
	sendMessage.Call(w.profile, 0x014b, 0, 0)
	current := -1
	for i, name := range w.awgNames {
		addCombo(w.profile, name)
		if strings.EqualFold(name, selected) || selected == "" && current == -1 {
			current = i
		}
	}
	if current >= 0 {
		sendMessage.Call(w.profile, 0x014e, uintptr(current), 0)
	} else {
		setText(w.profile, selected)
	}
}

func (w *gatewayWindow) modeChanged() {
	mode := comboIndex(w.mode)
	showWindow.Call(w.proxy, 0)
	showWindow.Call(w.profile, 0)
	for _, button := range w.vpnButtons {
		showWindow.Call(button, 0)
	}
	switch mode {
	case 1:
		w.refreshProfiles(getText(w.profile))
		showWindow.Call(w.profile, 5)
		for _, button := range w.vpnButtons {
			showWindow.Call(button, 5)
		}
		setText(w.hint, "Выберите активный туннель. Сохранённые профили можно включить в AmneziaWG.")
	case 2:
		setText(w.hint, "Подключите VPN в его приложении. Шлюз использует системную маршрутизацию Windows.")
	default:
		showWindow.Call(w.proxy, 5)
		setText(w.hint, "Для Happ обычно используется SOCKS5 на порту 10808.")
	}
}

func (w *gatewayWindow) selected() (route, bool, error) {
	checked, _, _ := sendMessage.Call(w.patch, 0x00f0, 0, 0) // BM_GETCHECK
	value := "direct"
	switch comboIndex(w.mode) {
	case 0:
		value = strings.TrimSpace(getText(w.proxy))
	case 1:
		name := strings.TrimSpace(getText(w.profile))
		if name == "" {
			return route{}, checked == 1, fmt.Errorf("Выберите профиль AmneziaWG.")
		}
		value = "amneziawg:" + name
	}
	r, err := parseRoute(value)
	return r, checked == 1, err
}

func (w *gatewayWindow) setup() {
	const tab = 0x00010000
	const editStyle = tab | 0x0080 // ES_AUTOHSCROLL
	title := w.control("STATIC", "Gemini Gateway", 0, 24, 17, 450, 38, 0, 0)
	sendMessage.Call(title, 0x30, w.heading, 1)
	w.control("STATIC", "Маршрут", 0, 24, 77, 95, 23, 0, 0)
	w.mode = w.control("COMBOBOX", "", idMode, 122, 72, 196, 160, tab|0x00200003, 0)
	addCombo(w.mode, "Happ / HTTP / SOCKS5")
	addCombo(w.mode, "AmneziaWG")
	addCombo(w.mode, "Системный VPN")
	w.proxy = w.control("EDIT", "socks5://127.0.0.1:10808", 0, 330, 72, 360, 26, editStyle, 0x200)
	w.profile = w.control("COMBOBOX", "", 0, 330, 72, 360, 180, tab|0x00200002, 0)
	w.hint = w.control("STATIC", "", 0, 24, 109, 666, 31, 0, 0)
	w.patch = w.control("BUTTON", "Обход региональной проверки клиента", 0, 24, 169, 455, 26, tab|3, 0)
	w.vpnButtons = []uintptr{
		w.button("Открыть AmneziaWG", idOpenVPN, 24, 133, 186),
		w.button("Подключить профиль", idStartVPN, 221, 133, 185),
		w.button("Отключить профиль", idStopVPN, 417, 133, 185),
	}
	w.button("Найти Happ", idFind, 24, 209, 137)
	w.button("Проверить маршрут", idProbe, 172, 209, 165)
	w.button("Применить маршрут", idApply, 348, 209, 177)
	w.button("Открыть Desktop", idDesktop, 24, 257, 157)
	w.button("Открыть IDE", idIDE, 192, 257, 132)
	w.button("Передать ссылку входа", idLogin, 335, 257, 194)
	w.status = w.control("STATIC", "Готово.", 0, 24, 305, 666, 34, 0, 0)
	w.logView = w.control("EDIT", "", 0, 24, 342, 666, 151, tab|0x00200844, 0x200) // ES_READONLY | ES_MULTILINE
	w.button("Остановить шлюз", idStop, 400, 508, 155)
	w.button("Выход", idExit, 566, 508, 124)

	index := uintptr(0)
	if r, err := parseRoute(w.state.saved.Route); err == nil {
		switch {
		case r.iface != "":

			index = 1
			w.refreshProfiles(r.iface)
		case r.proxy != nil:
			setText(w.proxy, r.value)
		default:
			index = 2
		}
	}
	check := uintptr(0)
	if w.state.saved.Patch {
		check = 1
	}
	sendMessage.Call(w.patch, 0x00f1, check, 0) // BM_SETCHECK
	w.setMode(index)
}

func (w *gatewayWindow) work(task func() error, success string) {
	if w.busy {
		return
	}
	w.busy = true
	for _, control := range append([]uintptr{w.mode, w.proxy, w.profile, w.patch}, w.buttons...) {
		enableWindow.Call(control, 0)
	}
	setText(w.status, "Выполняется…")
	go func() {
		err := task()
		w.enqueue(func() {
			w.busy = false
			for _, control := range append([]uintptr{w.mode, w.proxy, w.profile, w.patch}, w.buttons...) {
				enableWindow.Call(control, 1)
			}
			if err != nil {
				setText(w.status, err.Error())
				w.log(err.Error())
			} else {
				setText(w.status, success)
			}
		})
	}()
}

func (w *gatewayWindow) command(id uintptr) {
	if w.busy {
		return
	}
	switch id {
	case idFind:
		w.work(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			value, err := detectHapp(ctx)
			if err == nil {
				w.enqueue(func() { setText(w.proxy, value); w.setMode(0) })
			}
			return err
		}, "Локальный прокси найден. Проверьте маршрут.")
	case idOpenVPN:
		w.work(openAmnezia, "Подключите профиль и заново выберите AmneziaWG.")
	case idStartVPN, idStopVPN:
		r, patch, err := w.selected()
		if err != nil {
			setText(w.status, err.Error())
			return
		}
		start := id == idStartVPN
		success := "Профиль AmneziaWG отключён."
		if start {
			success = "AmneziaWG подключён. Маршрут применён."
		}
		w.work(func() error {
			if err := controlAmnezia(r.iface, start); err != nil {
				return err
			}
			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				_, err := vpnControl(r.iface)
				if (err == nil) == start {
					w.enqueue(func() { w.refreshProfiles(r.iface) })
					if start {
						if _, err := r.probe(context.Background()); err != nil {
							return err
						}
						return w.state.apply(r, patch)
					}
					return nil
				}
				time.Sleep(300 * time.Millisecond)
			}
			return fmt.Errorf("Windows не подтвердила состояние профиля. Проверьте его в AmneziaWG.")
		}, success)
	case idStop:
		if w.state.gateway != nil && alert(w.handle, "Gemini Gateway", "Остановить шлюз? Соединения открытых клиентов будут закрыты.", 0x24) != 6 {
			return
		}
		w.work(func() error { return w.state.stop(true) }, "Шлюз остановлен.")
	case idExit:
		w.exit()
	case idLogin:
		text, err := loginClipboard(w.handle)
		if err != nil {
			alert(w.handle, "Ссылка входа", err.Error(), 0x40)
			return
		}
		w.work(func() error { return w.state.forwardLogin(text) }, "Ссылка входа передана клиенту.")
	case idApply, idProbe, idDesktop, idIDE:
		r, patch, err := w.selected()
		if err != nil {
			setText(w.status, err.Error())
			return
		}
		switch id {
		case idApply:
			w.work(func() error { return w.state.apply(r, patch) }, "Маршрут применён.")
		case idProbe:
			w.work(func() error {
				code, err := r.probe(context.Background())
				if err != nil {
					return err
				}
				w.log(fmt.Sprintf("%s. Google HTTP %d, TLS работает.", r.label(), code))
				return nil
			}, "Google ответил по HTTPS.")
		default:
			kind := desktop
			if id == idIDE {
				kind = ide
			}
			source := w.state.findClient(kind)
			if source == "" && !w.state.saved.Clients[kind].alive() {
				source = pickExecutable(w.handle, kind)
				if source == "" {
					return
				}
			}
			w.work(func() error { return w.state.launch(kind, source, r, patch) },
				kind.String()+" открыт через Gateway.")
		}
	}
}

func (w *gatewayWindow) show() {
	showWindow.Call(w.handle, 9)
	user32.NewProc("SetForegroundWindow").Call(w.handle)
}

func (w *gatewayWindow) exit() {
	if w.busy {
		return
	}
	if w.state.gateway != nil && alert(w.handle, "Gemini Gateway", "Выйти из Gateway? Соединения открытых клиентов будут закрыты.", 0x24) != 6 {
		return
	}
	if err := w.state.stop(false); err != nil {
		alert(w.handle, "Восстановление ссылок входа", err.Error(), 0x30)
	}
	user32.NewProc("DestroyWindow").Call(w.handle)
}

func (w *gatewayWindow) initTray(icon uintptr) {
	w.icon.window, w.icon.id, w.icon.flags, w.icon.message, w.icon.icon = w.handle, 1, 7, wmTray, icon
	w.icon.size = uint32(unsafe.Sizeof(w.icon))
	copy(w.icon.tip[:], syscall.StringToUTF16("Gemini Gateway"))
	w.addTray()
}

func (w *gatewayWindow) addTray() {
	result, _, _ := shell32.NewProc("Shell_NotifyIconW").Call(0, uintptr(unsafe.Pointer(&w.icon)))
	w.tray = result != 0
}

func (w *gatewayWindow) trayMenu() {
	menu, _, _ := user32.NewProc("CreatePopupMenu").Call()
	if menu == 0 {
		return
	}
	defer user32.NewProc("DestroyMenu").Call(menu)
	add := user32.NewProc("AppendMenuW")
	add.Call(menu, 0, 1, uintptr(unsafe.Pointer(wide("Открыть Gemini Gateway"))))
	add.Call(menu, 0, 2, uintptr(unsafe.Pointer(wide("Выход"))))
	var point winPoint
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&point)))
	user32.NewProc("SetForegroundWindow").Call(w.handle)
	command, _, _ := user32.NewProc("TrackPopupMenu").Call(menu, 0x0102,
		uintptr(point.x), uintptr(point.y), 0, w.handle, 0)
	switch command {
	case 1:
		w.show()
	case 2:
		w.exit()
	}
	postMessage.Call(w.handle, 0, 0, 0)
}

func windowProc(hwnd uintptr, message uint32, wparam, lparam uintptr) uintptr {
	w := ui
	switch message {
	case 0x0111: // WM_COMMAND
		id, notice := wparam&0xffff, (wparam>>16)&0xffff
		if id == idMode && notice == 1 {
			w.modeChanged()
		} else if notice == 0 {
			w.command(id)
		}
		return 0
	case 0x0010: // WM_CLOSE
		if w.tray {
			showWindow.Call(hwnd, 0)
		} else {
			w.exit()
		}
		return 0
	case 0x0002: // WM_DESTROY
		shell32.NewProc("Shell_NotifyIconW").Call(2, uintptr(unsafe.Pointer(&w.icon)))
		user32.NewProc("PostQuitMessage").Call(0)
		return 0
	case 0x0016: // WM_ENDSESSION
		if wparam != 0 && !w.busy {
			w.state.stop(false)
		}
	case wmWork:
		w.drain()
		return 0
	case wmTray:
		switch lparam {
		case 0x0202:
			w.show()
		case 0x0205:
			w.trayMenu()
		}
		return 0
	default:
		if uintptr(message) == w.taskbarMessage && message != 0 {
			w.addTray()
			return 0
		}
	}
	result, _, _ := defWindow.Call(hwnd, uintptr(message), wparam, lparam)
	return result
}

func systemFont(size, weight uintptr) uintptr {
	font, _, _ := gdi32.NewProc("CreateFontW").Call(0-size, 0, 0, 0, weight, 0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(wide("Segoe UI"))))
	return font
}

func openWindow(root string, smoke bool) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	user32.NewProc("SetProcessDPIAware").Call()
	w := &gatewayWindow{dpi: 96}
	ui = w
	getDPI := user32.NewProc("GetDpiForSystem")
	if getDPI.Find() == nil {
		if dpi, _, _ := getDPI.Call(); dpi >= 96 {
			w.dpi = dpi
		}
	}
	var area struct{ left, top, right, bottom int32 }
	if ok, _, _ := user32.NewProc("SystemParametersInfoW").Call(48, 0, uintptr(unsafe.Pointer(&area)), 0); ok != 0 {
		w.dpi = min(w.dpi, uintptr((area.right-area.left)*96/730), uintptr((area.bottom-area.top)*96/595))
	}
	w.instance, _, _ = kernel32.NewProc("GetModuleHandleW").Call(0)
	w.font, w.heading = systemFont(w.scale(15), 400), systemFont(w.scale(30), 600)
	defer gdi32.NewProc("DeleteObject").Call(w.font)
	defer gdi32.NewProc("DeleteObject").Call(w.heading)
	icon, _, err := user32.NewProc("LoadIconW").Call(w.instance, appIconID)
	if icon == 0 {
		return fmt.Errorf("Не удалось загрузить значок Gemini Gateway: %w", err)
	}
	metrics := user32.NewProc("GetSystemMetrics")
	iconWidth, _, _ := metrics.Call(49)  // SM_CXSMICON
	iconHeight, _, _ := metrics.Call(50) // SM_CYSMICON
	const imageIcon = 1
	smallIcon, _, err := user32.NewProc("LoadImageW").Call(w.instance, appIconID, imageIcon, iconWidth, iconHeight, 0)
	if smallIcon == 0 {
		return fmt.Errorf("Не удалось загрузить малый значок Gemini Gateway: %w", err)
	}
	defer user32.NewProc("DestroyIcon").Call(smallIcon)

	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
	class := winClass{
		proc: windowCallback, name: wide(windowClass), instance: w.instance,
		icon: icon, smallIcon: smallIcon, cursor: cursor, background: 16,
	}
	class.size = uint32(unsafe.Sizeof(class))
	if result, _, err := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&class))); result == 0 {
		return err
	}
	w.state = newAppState(root, w.log)
	const style = 0x00ca0000 // caption, system menu and minimize button
	w.handle, _, _ = createWindow.Call(0, uintptr(unsafe.Pointer(wide(windowClass))),
		uintptr(unsafe.Pointer(wide("Gemini Gateway"))), style, 0x80000000, 0x80000000,
		w.scale(730), w.scale(595), 0, 0, w.instance, 0)
	if w.handle == 0 {
		return fmt.Errorf("Не удалось создать окно Gateway.")
	}
	w.setup()
	for _, control := range append([]uintptr{w.mode, w.proxy, w.profile, w.hint, w.patch, w.status, w.logView}, w.buttons...) {
		if control == 0 {
			user32.NewProc("DestroyWindow").Call(w.handle)
			return fmt.Errorf("Windows не удалось создать элементы окна Gateway.")
		}
	}
	if smoke {
		w.show()
		user32.NewProc("UpdateWindow").Call(w.handle)
		user32.NewProc("DestroyWindow").Call(w.handle)
		return nil
	}
	w.taskbarMessage, _, _ = user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	w.initTray(smallIcon)
	w.show()
	w.work(w.state.resume, "Готово. Выберите и проверьте маршрут.")
	var message winMessage
	for {
		result, _, err := user32.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		switch int32(result) {
		case -1:
			return err
		case 0:
			return nil
		}
		handled, _, _ := user32.NewProc("IsDialogMessageW").Call(w.handle, uintptr(unsafe.Pointer(&message)))
		if handled == 0 {
			user32.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&message)))
			user32.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&message)))
		}
	}
}

type openFileName struct {
	size                         uint32
	owner, instance              uintptr
	filter, customFilter         *uint16
	maxCustomFilter, filterIndex uint32
	file                         *uint16
	maxFile                      uint32
	fileTitle                    *uint16
	maxFileTitle                 uint32
	initialDir, title            *uint16
	flags                        uint32
	fileOffset, extensionOffset  uint16
	defaultExtension             *uint16
	customData, hook             uintptr
	template                     *uint16
	reserved                     uintptr
	reservedFlags, flagsEx       uint32
}

func pickExecutable(window uintptr, kind clientKind) string {
	filter := []uint16{'E', 'X', 'E', 0, '*', '.', 'e', 'x', 'e', 0, 0}
	filename := make([]uint16, 32768)
	options := openFileName{owner: window, filter: &filter[0], filterIndex: 1, file: &filename[0], maxFile: uint32(len(filename)),
		title: wide("Выберите exe установленного Antigravity " + kind.String()), flags: 0x00081808}
	options.size = uint32(unsafe.Sizeof(options))
	result, _, _ := comdlg32.NewProc("GetOpenFileNameW").Call(uintptr(unsafe.Pointer(&options)))
	if result == 0 {
		return ""
	}
	return syscall.UTF16ToString(filename)
}

func loginClipboard(window uintptr) (string, error) {
	message := fmt.Errorf("Скопируйте полную ссылку antigravity:// или antigravity-ide:// из браузера и снова нажмите эту кнопку.")
	open, _, _ := user32.NewProc("OpenClipboard").Call(window)
	if open == 0 {
		return "", message
	}
	defer user32.NewProc("CloseClipboard").Call()
	handle, _, _ := user32.NewProc("GetClipboardData").Call(13) // CF_UNICODETEXT
	if handle == 0 {
		return "", message
	}
	length, _, _ := kernel32.NewProc("GlobalSize").Call(handle)
	if length == 0 || length > 32002 || length%2 != 0 {
		return "", message
	}
	address, _, _ := kernel32.NewProc("GlobalLock").Call(handle)
	if address == 0 {
		return "", message
	}
	defer kernel32.NewProc("GlobalUnlock").Call(handle)
	buffer := make([]uint16, length/2)
	kernel32.NewProc("RtlMoveMemory").Call(uintptr(unsafe.Pointer(&buffer[0])), address, length)
	return strings.TrimSpace(syscall.UTF16ToString(buffer)), nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--ui-smoke-test" {
		dir, err := os.MkdirTemp("", "gemini-gateway-ui-")
		if err != nil {
			os.Exit(3)
		}
		err = openWindow(dir, true)
		os.RemoveAll(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		return
	}
	if len(os.Args) > 1 {
		if runTestCommand(os.Args[1:]) {
			return
		}
		if len(os.Args) != 3 || os.Args[1] != "--callback" {
			return
		}
	}
	local := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(local) {
		alert(0, "Gemini Gateway", "Не найдена папка LOCALAPPDATA.", 0x10)
		return
	}
	root := filepath.Join(local, "Gemini Gateway")
	if len(os.Args) == 3 {
		state := newAppState(root, func(string) {})
		if err := state.forwardLogin(os.Args[2]); err != nil {
			alert(0, "Gemini Gateway", err.Error(), 0x30)
		}
		return
	}
	mutex, first, err := installMutex()
	if err != nil {
		alert(0, "Gemini Gateway", err.Error(), 0x10)
		return
	}
	defer syscall.CloseHandle(mutex)
	if !first {
		hwnd, _, _ := user32.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(wide(windowClass))), 0)
		if hwnd != 0 {
			showWindow.Call(hwnd, 9)
			user32.NewProc("SetForegroundWindow").Call(hwnd)
		}
		return
	}
	if err := openWindow(root, false); err != nil {
		alert(0, "Gemini Gateway", err.Error(), 0x10)
	}
}
