// xuone-client runs the transplanted kcp-over-tcp client engine (FakeTCP +
// KCP brutal + smux) and exposes a local SOCKS5 proxy.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ZhMim99/Xu-One/internal/kcoapp"
)

var version = "dev"

func defaultConfigPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "kcp.yaml")
	}
	return "kcp.yaml"
}

func openClientLog() (io.WriteCloser, io.Writer) {
	logPath := os.Getenv("XUONE_LOG_FILE")
	if logPath == "" {
		base := os.Getenv("ProgramData")
		if base == "" {
			base = "."
		}
		logPath = filepath.Join(base, "XuOne", "logs", "client.log")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, os.Stderr
	}
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 10<<20 {
		_ = os.Remove(logPath + ".1")
		_ = os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, os.Stderr
	}
	// Keep the file write first so it still lands when started by Task Scheduler
	// without a console; interactive runs continue to see output on stderr.
	return f, io.MultiWriter(f, os.Stderr)
}

func main() {
	args := os.Args[1:]
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version" || args[0] == "version") {
		fmt.Printf("xuone-client %s (core kcp-over-tcp v1.6.1)\n", version)
		return
	}
	if len(args) > 0 && isTopLevel(args[0]) && args[0] != "client" {
		os.Exit(kcoapp.Run(args, os.Stdout, os.Stderr))
	}
	cfgPath := ""
	rest := make([]string, 0, len(args)+2)
	start := 0
	if len(args) > 0 && args[0] == "client" {
		start = 1
	}
	for i := start; i < len(args); i++ {
		a := args[i]
		if a == "-c" || a == "--c" {
			if i+1 < len(args) {
				cfgPath = args[i+1]
				i++
			}
			continue
		}
		if a == "-config" || a == "--config" {
			if i+1 < len(args) {
				cfgPath = args[i+1]
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-config=") {
			cfgPath = strings.TrimPrefix(a, "-config=")
			continue
		}
		rest = append(rest, a)
	}
	if cfgPath == "" {
		cfgPath = defaultConfigPath()
	}
	clientArgs := append([]string{"client", "-c", cfgPath}, rest...)
	logFile, out := openClientLog()
	code := kcoapp.Run(clientArgs, out, out)
	if logFile != nil {
		_ = logFile.Close()
	}
	os.Exit(code)
}

func isTopLevel(a string) bool {
	switch a {
	case "client", "server", "firewall-rules", "clash-provider", "help", "-h", "--help":
		return true
	}
	return false
}