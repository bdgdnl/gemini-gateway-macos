//go:build !windows

package main

import (
	"errors"
	"syscall"
)

func vpnControl(string) (func(string, string, syscall.RawConn) error, error) {
	return nil, errors.New("AmneziaWG недоступен.")
}
