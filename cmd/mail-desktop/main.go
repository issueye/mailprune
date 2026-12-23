// Command mail-desktop is the MailPrune desktop entry point.
package main

import (
	"fmt"
	"os"

	"github.com/learningdog1/mailprune/internal/version"
	"github.com/learningdog1/mailprune/ui"
)

func main() {
	for _, arg := range os.Args[1:] {
		switch arg {
		case "--version", "-version", "version":
			fmt.Println("mailprune", version.String())
			return
		case "--help", "-h", "help":
			fmt.Println("MailPrune — 本地邮箱客户端（IMAP/SMTP，数据不出本机）")
			fmt.Println()
			fmt.Println("用法: mailprune [--version] [--help]")
			fmt.Println("无参数启动桌面界面。数据目录含数据库、.secret.key 与附件，")
			fmt.Println("备份请拷贝整个数据目录。OAuth 登录需自备 client_id，见 README。")
			return
		}
	}
	if err := ui.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "mailprune:", err)
		os.Exit(1)
	}
}
