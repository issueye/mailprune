// Package ui is the desktop shell: account list and add-account form for P0.
// It talks only to the mailbox service.
package ui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/internal/app"
	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/mailbox"
	"github.com/learningdog1/mailprune/internal/store"
)

type uiState struct {
	app *app.App
	win *mygo.Window

	// Account list page state: loading / failed / empty are distinct.
	loaded   bool
	loadErr  string
	accounts []store.Account

	// Add-account form.
	showForm      bool
	presetName    string
	appliedPreset string
	email         string
	displayName   string
	secret        string
	showSecret    bool
	imapHost      string
	imapPort      string
	imapSecurity  mail.Security
	smtpHost      string
	smtpPort      string
	smtpSecurity  mail.Security
	authKind      mail.AuthKind
	busy          bool
	formErr       string
	formOK        string
	folders       []mail.Folder
}

func newUIState(a *app.App) *uiState {
	s := &uiState{app: a, presetName: "Gmail", imapPort: "993", smtpPort: "465"}
	s.applyPreset("Gmail")
	s.refresh()
	return s
}

// refresh reloads the account list (local SQLite, fast enough inline).
func (s *uiState) refresh() {
	accounts, err := s.app.Mailbox.ListAccounts(context.Background())
	s.loaded = true
	if err != nil {
		s.loadErr = err.Error()
		return
	}
	s.loadErr = ""
	s.accounts = accounts
}

func (s *uiState) preset() (name string, hint string) {
	for _, p := range s.app.Mailbox.Presets() {
		if p.Name == s.presetName {
			return p.Kind, p.SecretHint
		}
	}
	return "manual", ""
}

func (s *uiState) applyPreset(name string) {
	for _, p := range s.app.Mailbox.Presets() {
		if p.Name == name {
			s.appliedPreset = name
			s.imapHost, s.imapPort, s.imapSecurity = p.IMAPHost, strconv.Itoa(p.IMAPPort), p.IMAPSecurity
			s.smtpHost, s.smtpPort, s.smtpSecurity = p.SMTPHost, strconv.Itoa(p.SMTPPort), p.SMTPSecurity
			s.authKind = p.AuthKind
			return
		}
	}
}

func (s *uiState) input() mailbox.AccountInput {
	kind, _ := s.preset()
	imapPort, _ := strconv.Atoi(s.imapPort)
	smtpPort, _ := strconv.Atoi(s.smtpPort)
	settings := mail.Settings{
		Email: strings.TrimSpace(s.email), DisplayName: strings.TrimSpace(s.displayName),
		ProviderKind: kind,
		IMAPHost:     strings.TrimSpace(s.imapHost), IMAPPort: imapPort, IMAPSecurity: s.imapSecurity,
		SMTPHost: strings.TrimSpace(s.smtpHost), SMTPPort: smtpPort, SMTPSecurity: s.smtpSecurity,
		AuthKind: s.authKind,
	}
	return mailbox.AccountInput{Settings: settings, Secret: s.secret}
}

// runAsync runs work off the UI thread and applies the result on it.
// In tests (no window) it runs inline so clicks are deterministic.
func (s *uiState) runAsync(work func() error) {
	if s.win == nil {
		_ = work()
		return
	}
	go func() {
		err := work()
		s.win.Update(func() {
			if err != nil && s.formErr == "" {
				s.formErr = err.Error()
			}
		})
	}()
}

func (s *uiState) testConnection() {
	if s.busy {
		return
	}
	s.busy, s.formErr, s.formOK, s.folders = true, "", "", nil
	input := s.input()
	s.runAsync(func() error {
		result, err := s.app.Mailbox.TestConnection(context.Background(), input)
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.folders = result.Folders
			s.formOK = fmt.Sprintf("连接成功，共 %d 个文件夹", len(result.Folders))
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
		return nil
	})
}

func (s *uiState) saveAccount() {
	if s.busy {
		return
	}
	s.busy, s.formErr, s.formOK = true, "", ""
	input := s.input()
	s.runAsync(func() error {
		_, result, err := s.app.Mailbox.AddAccount(context.Background(), input)
		apply := func() {
			s.busy = false
			if err != nil {
				s.formErr = err.Error()
				return
			}
			s.folders = result.Folders
			s.formOK = "账号已保存"
			s.secret = ""
			s.showForm = false
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
		return nil
	})
}

func (s *uiState) deleteAccount(id int64) {
	_ = s.app.Mailbox.DeleteAccount(context.Background(), id)
	s.refresh()
}

// view is the whole window: header, account list or empty state, add form.
func (s *uiState) view(c *gui.Context) {
	t := c.Theme()
	if s.presetName != s.appliedPreset {
		s.applyPreset(s.presetName)
	}
	gui.Column(c).FillWidth().FillHeight().Padding(20).Gap(14).
		Background(t.Background).Children(func() {
		gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(10).Children(func() {
			gui.Text(c, "MailPrune").FontSize(20).Bold()
			gui.Text(c, "本地邮箱客户端").FontSize(13).TextColor(t.TextMuted)
			gui.Spacer(c)
			label := "添加账号"
			if s.showForm {
				label = "收起"
			}
			if components.Button(c, label, components.ButtonPrimary).Clicked() {
				s.showForm = !s.showForm
				s.showSecret = false
			}
		})

		if s.showForm {
			s.accountForm(c)
		}
		s.accountList(c)
	})
}

func (s *uiState) accountList(c *gui.Context) {
	t := c.Theme()
	gui.Column(c).FillWidth().Gap(8).Children(func() {
		gui.Text(c, "账号").FontSize(15).Bold()
		switch {
		case !s.loaded:
			gui.Text(c, "正在加载…").TextColor(t.TextMuted)
		case s.loadErr != "":
			gui.Text(c, "加载失败："+s.loadErr).TextColor(t.Danger)
			if components.Button(c, "重试", components.ButtonSecondary).Clicked() {
				s.refresh()
			}
		case len(s.accounts) == 0:
			gui.Text(c, "还没有账号").Bold()
			gui.Text(c, "点「添加账号」，选服务商预设，填邮箱与授权码，连接测试通过后保存。").
				TextColor(t.TextMuted)
		default:
			for _, account := range s.accounts {
				account := account
				gui.Row(c).FillWidth().Padding(10, 12).Radius(8).Gap(10).
					Background(t.Surface).AlignItems(gui.Center).Children(func() {
					gui.Column(c).Grow(1).Gap(2).Children(func() {
						title := account.Settings.Email
						if account.Settings.DisplayName != "" {
							title = account.Settings.DisplayName + " <" + account.Settings.Email + ">"
						}
						gui.Text(c, title).Bold().SingleLine()
						gui.Text(c, fmt.Sprintf("%s · %s · 凭据 %s",
							account.Settings.ProviderKind, account.Settings.IMAPHost, account.SecretMask)).
							FontSize(12).TextColor(t.TextMuted).SingleLine()
					})
					if components.Button(c, "删除", components.ButtonOutline).Clicked() {
						s.deleteAccount(account.ID)
					}
				})
			}
		}
	})
}

func (s *uiState) accountForm(c *gui.Context) {
	t := c.Theme()
	_, hint := s.preset()
	gui.Column(c).FillWidth().Padding(14).Radius(8).Gap(10).
		Background(t.Surface).Children(func() {
		gui.Text(c, "添加账号").FontSize(15).Bold()

		names := make([]string, 0)
		for _, p := range s.app.Mailbox.Presets() {
			names = append(names, p.Name)
		}
		field(c, "服务商", func() {
			sel := components.Select(c, &s.presetName)
			sel.Trigger.Label("服务商")
			sel.Trigger.Children(func() { components.Text(c, s.presetName).SingleLine() })
			sel.Popup(func(panel gui.Element) {
				for _, name := range names {
					item := sel.Item(name)
					item.Children(func() { components.Text(c, name).SingleLine() })
				}
			})
		})
		field(c, "邮箱地址", func() {
			components.TextBox(c, &s.email, components.TextBoxOptions{}).
				FillWidth().Placeholder("you@example.com")
		})
		field(c, "显示名称（可选）", func() {
			components.TextBox(c, &s.displayName, components.TextBoxOptions{}).FillWidth()
		})
		field(c, "密码 / 授权码", func() {
			gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
				gui.Column(c).Grow(1).Children(func() {
					box := components.TextBox(c, &s.secret, components.TextBoxOptions{}).
						FillWidth().Placeholder(hint)
					if !s.showSecret {
						box.Password()
					}
				})
				label := "显示"
				if s.showSecret {
					label = "隐藏"
				}
				if components.Button(c, label, components.ButtonSecondary).Clicked() {
					s.showSecret = !s.showSecret
				}
			})
		})
		gui.Row(c).FillWidth().Gap(10).Children(func() {
			gui.Column(c).Grow(1).Children(func() {
				field(c, "IMAP 服务器", func() {
					components.TextBox(c, &s.imapHost, components.TextBoxOptions{}).FillWidth()
				})
			})
			gui.Column(c).Width(90).Children(func() {
				field(c, "端口", func() {
					components.TextBox(c, &s.imapPort, components.TextBoxOptions{}).FillWidth()
				})
			})
		})
		gui.Row(c).FillWidth().Gap(10).Children(func() {
			gui.Column(c).Grow(1).Children(func() {
				field(c, "SMTP 服务器", func() {
					components.TextBox(c, &s.smtpHost, components.TextBoxOptions{}).FillWidth()
				})
			})
			gui.Column(c).Width(90).Children(func() {
				field(c, "端口", func() {
					components.TextBox(c, &s.smtpPort, components.TextBoxOptions{}).FillWidth()
				})
			})
		})

		if s.formErr != "" {
			gui.Text(c, s.formErr).TextColor(t.Danger)
		}
		if s.formOK != "" {
			gui.Text(c, s.formOK).TextColor(t.Success)
		}
		if len(s.folders) > 0 {
			gui.Column(c).Gap(2).Children(func() {
				gui.Text(c, "文件夹").Bold().FontSize(13)
				for _, folder := range s.folders {
					label := folder.Name
					if folder.Special != "" {
						label += "（" + string(folder.Special) + "）"
					}
					gui.Text(c, label).FontSize(12).TextColor(t.TextMuted).SingleLine()
				}
			})
		}

		gui.Row(c).Gap(10).Children(func() {
			testLabel := "连接测试"
			saveLabel := "测试并保存"
			if s.busy {
				testLabel, saveLabel = "测试中…", "保存中…"
			}
			if components.Button(c, testLabel, components.ButtonSecondary).Clicked() {
				s.testConnection()
			}
			if components.Button(c, saveLabel, components.ButtonPrimary).Clicked() {
				s.saveAccount()
			}
		})
		gui.Text(c, "凭据加密保存在本机，界面只显示掩码。备份请拷贝整个数据目录（含 .secret.key）。").
			FontSize(12).TextColor(t.TextMuted)
	})
}

func field(c *gui.Context, label string, build func()) {
	gui.Column(c).Gap(4).Children(func() {
		gui.Text(c, label).FontSize(13).Bold()
		build()
	})
}
