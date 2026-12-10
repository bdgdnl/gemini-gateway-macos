package main

import (
	"errors"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

const amneziaServicePrefix = "AmneziaWGTunnel$"
const serviceRegistry = `SYSTEM\CurrentControlSet\Services`

// Prefix of IP_ADAPTER_ADDRESSES through Ipv6IfIndex (Windows x64).
type adapterAddress struct {
	length, ipv4Index                uint32
	next                             *adapterAddress
	adapterName                      *byte
	unicast, anycast, multicast, dns uintptr
	dnsSuffix, description, name     *uint16
	physicalAddress                  [8]byte
	physicalLen, flags, mtu, ifType  uint32
	operStatus, ipv6Index            uint32
}

type awgAdapter struct {
	name       string
	ipv4, ipv6 uint32
}

func adapterName(s *uint16) string {
	if s == nil {
		return ""
	}
	length := 0
	for *(*uint16)(unsafe.Add(unsafe.Pointer(s), 2*length)) != 0 {
		length++
	}
	return syscall.UTF16ToString(unsafe.Slice(s, length))
}

func amneziaAdapters() ([]awgAdapter, error) {
	call := syscall.NewLazyDLL("iphlpapi.dll").NewProc("GetAdaptersAddresses")
	size := uint32(15 << 10)
	for range 3 {
		buffer := make([]byte, size)
		ret, _, _ := call.Call(syscall.AF_UNSPEC, 0x100, 0, uintptr(unsafe.Pointer(&buffer[0])), uintptr(unsafe.Pointer(&size)))
		if ret == 111 { // ERROR_BUFFER_OVERFLOW
			continue
		}
		if ret != 0 {
			return nil, syscall.Errno(ret)
		}
		var adapters []awgAdapter
		for a := (*adapterAddress)(unsafe.Pointer(&buffer[0])); a != nil; a = a.next {
			if a.operStatus == 1 && strings.Contains(strings.ToLower(adapterName(a.description)), "amneziawg") {
				adapters = append(adapters, awgAdapter{adapterName(a.name), a.ipv4Index, a.ipv6Index})
			}
		}
		return adapters, nil
	}
	return nil, errors.New("Windows не удалось прочитать список сетевых адаптеров.")
}

func vpnControl(name string) (func(string, string, syscall.RawConn) error, error) {
	adapters, err := amneziaAdapters()
	if err != nil {
		return nil, err
	}
	for _, adapter := range adapters {
		if !strings.EqualFold(name, adapter.name) {
			continue
		}
		return func(network, _ string, conn syscall.RawConn) error {
			const unicastIf = 31 // IP_UNICAST_IF and IPV6_UNICAST_IF
			level, index := syscall.IPPROTO_IP, bits.ReverseBytes32(adapter.ipv4)
			if network == "tcp6" {
				level, index = syscall.IPPROTO_IPV6, adapter.ipv6
			}
			if index == 0 {
				return errors.New("Семейство IP недоступно на адаптере AmneziaWG.")
			}
			var bindErr error
			err := conn.Control(func(fd uintptr) {
				bindErr = syscall.SetsockoptInt(syscall.Handle(fd), level, unicastIf, int(index))
			})
			return errors.Join(err, bindErr)
		}, nil
	}
	return nil, errors.New("Туннель AmneziaWG отключён. Включите выбранный профиль в клиенте AmneziaWG.")
}

func amneziaProfiles() []string {
	var names []string
	add := func(name string) {
		if name != "" && !slices.ContainsFunc(names, func(s string) bool { return strings.EqualFold(name, s) }) {
			names = append(names, name)
		}
	}
	adapters, _ := amneziaAdapters()
	for _, adapter := range adapters {
		add(adapter.name)
	}
	services, _ := registryNames(syscall.HKEY_LOCAL_MACHINE, serviceRegistry)
	for _, name := range services {
		if profile, ok := strings.CutPrefix(name, amneziaServicePrefix); ok {
			add(profile)
		}
	}
	slices.Sort(names)
	return names
}

func openAmnezia() error {
	for _, root := range []string{os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if root == "" {
			continue
		}
		for _, name := range []string{`AmneziaWG\amneziawg.exe`, `AmneziaVPN\AmneziaVPN.exe`} {
			path := filepath.Join(root, name)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return launchShell("open", path)
			}
		}
	}
	return errors.New("Откройте установленный клиент AmneziaWG или AmneziaVPN и подключите профиль.")
}

func controlAmnezia(name string, start bool) error {
	if name == "" || strings.ContainsAny(name, "\\/") {
		return errors.New("Выберите профиль AmneziaWG.")
	}
	openSC := advapi32.NewProc("OpenSCManagerW")
	openService := advapi32.NewProc("OpenServiceW")
	closeService := advapi32.NewProc("CloseServiceHandle")
	manager, _, err := openSC.Call(0, 0, 1) // SC_MANAGER_CONNECT
	if manager == 0 {
		return err
	}
	defer closeService.Call(manager)
	access := uintptr(0x20) // SERVICE_STOP
	if start {
		access = 0x10 // SERVICE_START
	}
	service, _, err := openService.Call(manager, uintptr(unsafe.Pointer(wide(amneziaServicePrefix+name))), access)
	if service == 0 {
		return errors.New("Windows не разрешила управлять этим профилем. Используйте клиент AmneziaWG.")
	}
	defer closeService.Call(service)
	if start {
		result, _, err := advapi32.NewProc("StartServiceW").Call(service, 0, 0)
		if result == 0 && !errors.Is(err, syscall.Errno(1056)) { // ERROR_SERVICE_ALREADY_RUNNING
			return errors.New("Не удалось запустить профиль. Используйте клиент AmneziaWG.")
		}
		return nil
	}
	var status [7]uint32 // SERVICE_STATUS
	result, _, err := advapi32.NewProc("ControlService").Call(service, 1, uintptr(unsafe.Pointer(&status[0])))
	if result == 0 && !errors.Is(err, syscall.Errno(1062)) { // ERROR_SERVICE_NOT_ACTIVE
		return errors.New("Не удалось отключить профиль. Используйте клиент AmneziaWG.")
	}
	return nil
}
