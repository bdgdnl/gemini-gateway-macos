package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
)

func wide(s string) *uint16 { return syscall.StringToUTF16Ptr(s) }

type registryValue struct {
	Type uint32
	Text string
}

func readRegistry(root syscall.Handle, path, name string) (registryValue, error) {
	var key syscall.Handle
	if err := syscall.RegOpenKeyEx(root, wide(path), 0, syscall.KEY_QUERY_VALUE, &key); err != nil {
		return registryValue{}, err
	}
	defer syscall.RegCloseKey(key)
	var kind, count uint32
	if err := syscall.RegQueryValueEx(key, wide(name), nil, &kind, nil, &count); err != nil {
		return registryValue{}, err
	}
	if (kind != syscall.REG_SZ && kind != syscall.REG_EXPAND_SZ) || count > 128<<10 || count%2 != 0 {
		return registryValue{}, fmt.Errorf("неподдерживаемое значение реестра Windows")
	}
	if count == 0 {
		return registryValue{Type: kind}, nil
	}
	text := make([]uint16, count/2)
	if err := syscall.RegQueryValueEx(key, wide(name), nil, &kind, (*byte)(unsafe.Pointer(&text[0])), &count); err != nil {
		return registryValue{}, err
	}
	return registryValue{Type: kind, Text: syscall.UTF16ToString(text[:count/2])}, nil
}

func putRegistry(path, name string, value registryValue) error {
	var key syscall.Handle
	ret, _, _ := advapi32.NewProc("RegCreateKeyExW").Call(
		uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(wide(path))), 0, 0, 0, syscall.KEY_SET_VALUE, 0, uintptr(unsafe.Pointer(&key)), 0,
	)
	if ret != 0 {
		return syscall.Errno(ret)
	}
	defer syscall.RegCloseKey(key)
	if value.Type == 0 {
		ret, _, _ = advapi32.NewProc("RegDeleteValueW").Call(uintptr(key), uintptr(unsafe.Pointer(wide(name))))
		if ret == uintptr(syscall.ERROR_FILE_NOT_FOUND) {
			return nil
		}
	} else {
		encoded, err := syscall.UTF16FromString(value.Text)
		if err != nil {
			return err
		}
		ret, _, _ = advapi32.NewProc("RegSetValueExW").Call(
			uintptr(key), uintptr(unsafe.Pointer(wide(name))), 0, uintptr(value.Type), uintptr(unsafe.Pointer(&encoded[0])), uintptr(len(encoded)*2),
		)
		runtime.KeepAlive(encoded)
	}
	if ret != 0 {
		return syscall.Errno(ret)
	}
	return nil
}

func registryKeyExists(path string) (bool, error) {
	var key syscall.Handle
	err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, wide(path), 0, syscall.KEY_READ, &key)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	syscall.RegCloseKey(key)
	return true, nil
}

func removeEmptyRegistryKey(path string) error {
	var key syscall.Handle
	err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, wide(path), 0, syscall.KEY_READ, &key)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return nil
	}
	if err != nil {
		return err
	}
	var subkeys, values uint32
	err = syscall.RegQueryInfoKey(key, nil, nil, nil, &subkeys, nil, nil, &values, nil, nil, nil, nil)
	syscall.RegCloseKey(key)
	if err != nil || subkeys != 0 || values != 0 {
		return err
	}
	code, _, _ := advapi32.NewProc("RegDeleteKeyW").Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(wide(path))))
	if code != 0 && code != uintptr(syscall.ERROR_FILE_NOT_FOUND) {
		return syscall.Errno(code)
	}
	return nil
}

func registryNames(root syscall.Handle, path string) ([]string, error) {
	var key syscall.Handle
	if err := syscall.RegOpenKeyEx(root, wide(path), 0, syscall.KEY_ENUMERATE_SUB_KEYS, &key); err != nil {
		return nil, err
	}
	defer syscall.RegCloseKey(key)
	var names []string
	var name [256]uint16
	for i := uint32(0); ; i++ {
		size := uint32(len(name))
		err := syscall.RegEnumKeyEx(key, i, &name[0], &size, nil, nil, nil, nil)
		if errors.Is(err, syscall.Errno(259)) { // ERROR_NO_MORE_ITEMS
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		names = append(names, syscall.UTF16ToString(name[:size]))
	}
}

func expandRegistry(value registryValue) string {
	if value.Type != syscall.REG_EXPAND_SZ {
		return value.Text
	}
	buffer := make([]uint16, 32768)
	n, _, _ := kernel32.NewProc("ExpandEnvironmentStringsW").Call(
		uintptr(unsafe.Pointer(wide(value.Text))), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)),
	)
	if n == 0 || n > uintptr(len(buffer)) {
		return ""
	}
	return syscall.UTF16ToString(buffer)
}

func launchShell(action, path string) error {
	code, _, _ := shell32.NewProc("ShellExecuteW").Call(0, uintptr(unsafe.Pointer(wide(action))), uintptr(unsafe.Pointer(wide(path))), 0, 0, 1)
	if code <= 32 {
		return fmt.Errorf("Windows не удалось открыть %s.", filepath.Base(path))
	}
	return nil
}

func saveJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeLocalFile(path, data)
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func writeLocalFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	const replaceExisting = 1
	result, _, err := kernel32.NewProc("MoveFileExW").Call(
		uintptr(unsafe.Pointer(wide(f.Name()))), uintptr(unsafe.Pointer(wide(path))), replaceExisting,
	)
	if result == 0 {
		return err
	}
	return nil
}

func under(path, parent string) bool {
	relative, err := filepath.Rel(parent, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
