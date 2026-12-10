package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
)

var version = "dev"

func runTestCommand(args []string) bool {
	switch args[0] {
	case "--version":
		fmt.Println(version)
	case "--patch-asar-test":
		if len(args) != 4 {
			os.Exit(2)
		}
		source, err := os.ReadFile(args[1])
		if err != nil {
			os.Exit(3)
		}
		patched, err := patchASAR(source, args[3])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if err := os.WriteFile(args[2], patched.archive, 0600); err != nil {
			os.Exit(3)
		}
		fmt.Println(patched.newHash)
	case "--patch-pe-test":
		if len(args) != 4 || len(args[2]) != 64 || len(args[3]) != 64 {
			os.Exit(2)
		}
		if err := updateEmbeddedIntegrity(args[1], args[2], args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
	case "--serve-test":
		config := map[string]string{"--proxy": "direct"}
		if len(args)%2 != 1 {
			os.Exit(2)
		}
		for i := 1; i < len(args); i += 2 {
			config[args[i]] = args[i+1]
		}
		upstream, err := url.Parse(config["--upstream"])
		if err != nil || upstream.Scheme != "http" || upstream.Hostname() != "127.0.0.1" ||
			upstream.User != nil || upstream.Port() == "" || upstream.Path != "" || upstream.RawQuery != "" ||
			upstream.ForceQuery || upstream.Fragment != "" {
			os.Exit(2)
		}
		r, err := parseRoute(config["--proxy"])
		if err != nil || r.proxy != nil && r.proxy.Hostname() != "127.0.0.1" || r.iface != "" {
			os.Exit(2)
		}
		g, err := startGateway(config["--resume-endpoint"], upstream.String(), r, true, func(string) {})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		fmt.Println(g.endpoint)
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
		<-stop
		g.stop()
	case "--socket-bind-test":
		if len(args) != 3 {
			os.Exit(2)
		}
		port, err := strconv.Atoi(args[1])
		if err != nil || port < 1024 || port > 65535 {
			os.Exit(2)
		}
		control, err := vpnControl(args[2])
		if err != nil {
			os.Exit(3)
		}
		conn, err := (&net.Dialer{Control: control}).Dial("tcp", net.JoinHostPort("127.0.0.1", args[1]))
		if err != nil {
			os.Exit(3)
		}
		conn.Close()
	default:
		return false
	}
	return true
}
