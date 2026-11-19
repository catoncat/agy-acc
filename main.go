package main

import (
	"fmt"
	"os"
	"strings"
)

var (
	appVersion = "1.0.0"
	gitCommit  = "dev"
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		os.Exit(cmdStatus(nil))
	}

	sub := strings.TrimSpace(args[0])
	rest := args[1:]

	if isDigitsOnly(sub) {
		os.Exit(cmdUse(args))
	}

	switch sub {
	case "status", "usage":
		os.Exit(cmdStatus(rest))
	case "refresh":
		os.Exit(cmdStatus(append([]string{"--refresh"}, rest...)))
	case "use", "switch":
		os.Exit(cmdUse(rest))
	case "add":
		os.Exit(cmdAddOrLogin(false, rest))
	case "login":
		os.Exit(cmdAddOrLogin(true, rest))
	case "capture":
		os.Exit(cmdCapture(rest))
	case "label":
		os.Exit(cmdLabel(rest))
	case "swap":
		os.Exit(cmdSwap(rest))
	case "remove", "rm", "delete":
		os.Exit(cmdRemove(rest))
	case "reload-rex":
		os.Exit(cmdReloadRex(rest))
	case "service":
		os.Exit(cmdService(rest))
	case "doctor":
		os.Exit(cmdDoctor(rest))
	case "version", "-v", "--version":
		fmt.Printf("agy-acc %s (%s)\n", appVersion, gitCommit)
	case "daemon":
		addr := resolveListenAddr()
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--addr" && i+1 < len(rest) {
				i++
				addr = rest[i]
			} else if strings.HasPrefix(rest[i], "--addr=") {
				addr = strings.TrimPrefix(rest[i], "--addr=")
			}
		}
		if err := runDaemon(addr); err != nil {
			fmt.Fprintf(os.Stderr, "agy-acc daemon error: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		printHelp()
	default:
		if strings.HasPrefix(sub, "-") {
			os.Exit(cmdStatus(args))
		}
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", sub)
		printHelp()
		os.Exit(1)
	}
}
