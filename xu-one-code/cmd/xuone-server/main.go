// xuone-server runs the transplanted kcp-over-tcp server engine (FakeTCP +
// KCP brutal + smux).
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/ZhMim99/Xu-One/internal/kcoapp"
)

var version = "dev"

const defaultConfigPath = "/etc/xu-one/kcp.yaml"

func main() {
	args := os.Args[1:]
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version" || args[0] == "version") {
		fmt.Printf("xuone-server %s (core kcp-over-tcp v1.6.1)\n", version)
		return
	}
	if len(args) > 0 && isTopLevel(args[0]) {
		os.Exit(kcoapp.Run(args, os.Stdout, os.Stderr))
	}
	cfgPath := ""
	autoFWSet := false
	rest := make([]string, 0, len(args)+3)
	for i := 0; i < len(args); i++ {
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
		if a == "-auto-firewall" || strings.HasPrefix(a, "-auto-firewall=") || a == "--auto-firewall" || strings.HasPrefix(a, "--auto-firewall=") {
			autoFWSet = true
		}
		rest = append(rest, a)
	}
	if cfgPath == "" {
		cfgPath = defaultConfigPath
	}
	serverArgs := make([]string, 0, len(rest)+4)
	serverArgs = append(serverArgs, "server", "-c", cfgPath)
	if !autoFWSet {
		serverArgs = append(serverArgs, "--auto-firewall=false")
	}
	serverArgs = append(serverArgs, rest...)
	os.Exit(kcoapp.Run(serverArgs, os.Stdout, os.Stderr))
}

func isTopLevel(a string) bool {
	switch a {
	case "client", "server", "firewall-rules", "clash-provider", "help", "-h", "--help":
		return true
	}
	return false
}