package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(argv []string) int {
	if len(argv) == 0 {
		return runGUI()
	}

	switch argv[0] {
	case "start":
		return runStartCmd(argv[1:])
	case "stop":
		return runStop(argv[1:])
	case "status":
		return runStatus(argv[1:])
	case "restart":
		return runRestart(argv[1:])
	case "logs":
		return runLogs(argv[1:])
	case "--help", "-h":
		fmt.Println(usageText)
		return 0
	case "--version", "-V":
		fmt.Println(appVersion)
		return 0
	default:
		if strings.HasPrefix(argv[0], "-") {
			// 无子命令直接带标志：按无界面常驻（start）处理。
			return runStartCmd(argv)
		}
		fmt.Fprintf(os.Stderr, "错误: 未知命令 %q\n\n%s\n", argv[0], usageText)
		return 2
	}
}
