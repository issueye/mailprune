package ui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Network proxy settings UI (P17): a global-proxy modal from the
// header overflow menu, and a per-account override section in the
// account form. Minimal style: ghost buttons, hairlines, SVG icons;
// passwords are masked with a show toggle and never shown back
// (empty field keeps the stored one).

// proxyForm is one editable proxy endpoint (global or per-account).
type proxyForm struct {
	kind     mail.ProxyKind // "" = direct (global form only)
	host     string
	port     string
	username string
	password string
	showPass bool
	mask     string // stored password mask, for the placeholder
}

func (f *proxyForm) load(p mail.Proxy, mask string) {
	f.kind, f.host, f.username = p.Kind, p.Host, p.Username
	f.port = ""
	if p.Port != 0 {
		f.port = strconv.Itoa(p.Port)
	}
	f.password, f.showPass, f.mask = "", false, mask
}

// value parses the form; direct (kind "") yields the zero proxy.
func (f *proxyForm) value() (mail.Proxy, error) {
	if f.kind == "" {
		return mail.Proxy{}, nil
	}
	port, err := parsePort("代理", f.port)
	if err != nil {
		return mail.Proxy{}, err
	}
	return mail.Proxy{Kind: f.kind, Host: strings.TrimSpace(f.host), Port: port,
		Username: strings.TrimSpace(f.username), Password: f.password}, nil
}

// proxyKindPicker is the 直连/SOCKS5/HTTP CONNECT toggle row; with
// allowDirect=false the direct choice is omitted (per-account
// custom section, where mode is picked separately).
func proxyKindPicker(c *gui.Context, kind *mail.ProxyKind, allowDirect bool) {
	options := []struct {
		label string
		value mail.ProxyKind
	}{}
	if allowDirect {
		options = append(options, struct {
			label string
			value mail.ProxyKind
		}{"直连", ""})
	}
	options = append(options,
		struct {
			label string
			value mail.ProxyKind
		}{"SOCKS5", mail.ProxySOCKS5},
		struct {
			label string
			value mail.ProxyKind
		}{"HTTP CONNECT", mail.ProxyHTTP})
	gui.Row(c).Gap(6).Wrap().Children(func() {
		for _, option := range options {
			option := option
			label := option.label
			style := components.ButtonGhost
			if *kind == option.value {
				label += "（已选）"
				style = components.ButtonSecondary
			}
			if components.Button(c, label, style).Clicked() {
				*kind = option.value
			}
		}
	})
}

// proxyFields renders host/port/username/password for a form whose
// kind is already chosen (non-direct).
func proxyFields(c *gui.Context, f *proxyForm) {
	gui.Row(c).FillWidth().Gap(10).Children(func() {
		gui.Column(c).Grow(1).Children(func() {
			field(c, "代理服务器", func() {
				components.TextBox(c, &f.host, components.TextBoxOptions{}).
					FillWidth().Placeholder("127.0.0.1 / proxy.example.com")
			})
		})
		gui.Column(c).Width(90).Children(func() {
			field(c, "端口", func() {
				components.TextBox(c, &f.port, components.TextBoxOptions{}).
					FillWidth().Placeholder("1080")
			})
		})
	})
	gui.Row(c).FillWidth().Gap(10).Children(func() {
		gui.Column(c).Grow(1).Children(func() {
			field(c, "用户名（可选）", func() {
				components.TextBox(c, &f.username, components.TextBoxOptions{}).FillWidth()
			})
		})
		gui.Column(c).Grow(1).Children(func() {
			field(c, "密码（可选，加密存本机）", func() {
				gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
					gui.Column(c).Grow(1).Children(func() {
						placeholder := "代理密码"
						if f.mask != "" {
							placeholder = "已保存 " + f.mask + "，留空保持不变"
						}
						box := components.TextBox(c, &f.password, components.TextBoxOptions{}).
							FillWidth().Placeholder(placeholder)
						if !f.showPass {
							box.Password()
						}
					})
					label := "显示"
					if f.showPass {
						label = "隐藏"
					}
					if components.Button(c, label, components.ButtonGhost).Clicked() {
						f.showPass = !f.showPass
					}
				})
			})
		})
	})
}

// openProxyModal loads the saved global proxy into the form.
func (s *uiState) openProxyModal() {
	p, mask, err := s.app.Mailbox.GlobalProxy()
	if err != nil {
		s.note = "读取代理设置失败：" + err.Error()
		return
	}
	s.globalProxy.load(p, mask)
	s.proxyErr, s.proxyOK = "", ""
	// Test target defaults to the first account's IMAP endpoint.
	s.proxyTestHost, s.proxyTestPort, s.proxyTestSecurity = "", "", mail.SecurityTLS
	if len(s.accounts) > 0 {
		set := s.accounts[0].Account.Settings
		s.proxyTestHost = set.IMAPHost
		s.proxyTestPort = strconv.Itoa(set.IMAPPort)
		s.proxyTestSecurity = set.IMAPSecurity
	}
	s.proxyModal = true
}

// proxyModalView is the global proxy dialog.
func (s *uiState) proxyModalView(c *gui.Context, width float32) {
	if !s.proxyModal {
		return
	}
	t := c.Theme()
	gui.Modal(c, &s.proxyModal, func() {
		panelW := float32(560)
		if width > 0 && width-48 < panelW {
			panelW = width - 48
		}
		gui.Column(c).Width(panelW).MaxHeight(660).Padding(16).Radius(12).Gap(12).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(8).Children(func() {
				icon(c, iconGlobe, 16, t.TextMuted)
				gui.Text(c, "网络代理").FontSize(fontTitle).Bold().Grow(1)
				if iconButton(c, iconX, "关闭", components.ButtonGhost).Clicked() {
					s.proxyModal = false
				}
			})
			gui.Text(c, "全局代理：所有账号默认经此连接（IMAP、SMTP、OAuth token、连接测试）；单个账号可在编辑账号时覆盖为直连或自定义代理。代理失败不会回退直连。").
				FontSize(fontMeta).TextColor(t.TextMuted)
			field(c, "代理类型", func() {
				proxyKindPicker(c, &s.globalProxy.kind, true)
			})
			if s.globalProxy.kind != "" {
				proxyFields(c, &s.globalProxy)
				hairline(c)
				gui.Text(c, "连通测试（经代理连目标 IMAP 端口读问候）").
					FontSize(fontMeta).Bold().TextColor(t.TextMuted)
				gui.Row(c).FillWidth().Gap(10).Children(func() {
					gui.Column(c).Grow(1).Children(func() {
						field(c, "测试目标 IMAP 服务器", func() {
							components.TextBox(c, &s.proxyTestHost, components.TextBoxOptions{}).
								FillWidth().Placeholder("imap.example.com")
						})
					})
					gui.Column(c).Width(90).Children(func() {
						field(c, "端口", func() {
							components.TextBox(c, &s.proxyTestPort, components.TextBoxOptions{}).
								FillWidth().Placeholder("993")
						})
					})
				})
				field(c, "目标安全模式", func() {
					securityPicker(c, &s.proxyTestSecurity)
				})
			}
			if s.proxyErr != "" {
				gui.Text(c, s.proxyErr).FontSize(fontMeta).TextColor(t.Danger)
			}
			if s.proxyOK != "" {
				gui.Text(c, s.proxyOK).FontSize(fontMeta).TextColor(t.Success)
			}
			gui.Row(c).Gap(10).Wrap().Children(func() {
				if s.globalProxy.kind != "" {
					label := "测试代理"
					if s.proxyBusy {
						label = "测试中…"
					}
					if components.Button(c, label, components.ButtonGhost).Clicked() {
						s.testGlobalProxy()
					}
				}
				if components.Button(c, "保存", components.ButtonGhost).Clicked() {
					s.saveGlobalProxy()
				}
				if components.Button(c, "取消", components.ButtonGhost).Clicked() {
					s.proxyModal = false
				}
			})
			gui.Text(c, "目标域名由代理远程解析，本机不解析；TLS 仍端到端校验证书。浏览器打开的 OAuth 授权页走系统网络，不经此代理。").
				FontSize(fontMeta).TextColor(t.TextMuted)
		})
	})
}

func (s *uiState) saveGlobalProxy() {
	p, err := s.globalProxy.value()
	if err != nil {
		s.proxyErr, s.proxyOK = err.Error(), ""
		return
	}
	if err := s.app.Mailbox.SetGlobalProxy(p); err != nil {
		s.proxyErr, s.proxyOK = err.Error(), ""
		return
	}
	s.proxyModal = false
	if p.Enabled() {
		s.note = fmt.Sprintf("全局代理已保存：%s %s:%d", proxyKindLabel(p.Kind), p.Host, p.Port)
	} else {
		s.note = "全局代理已关闭（直连）"
	}
	s.refresh()
}

func (s *uiState) testGlobalProxy() {
	if s.proxyBusy {
		return
	}
	p, err := s.globalProxy.value()
	if err != nil {
		s.proxyErr, s.proxyOK = err.Error(), ""
		return
	}
	port, err := parsePort("测试目标", s.proxyTestPort)
	if err != nil {
		s.proxyErr, s.proxyOK = err.Error(), ""
		return
	}
	host, security := strings.TrimSpace(s.proxyTestHost), s.proxyTestSecurity
	s.proxyBusy, s.proxyErr, s.proxyOK = true, "", ""
	s.runAsync(func() {
		greeting, err := s.app.Mailbox.TestProxy(context.Background(), p, host, port, security)
		apply := func() {
			s.proxyBusy = false
			if err != nil {
				s.proxyErr = err.Error()
				return
			}
			s.proxyOK = "代理连通，服务器问候：" + greeting
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func proxyKindLabel(kind mail.ProxyKind) string {
	switch kind {
	case mail.ProxySOCKS5:
		return "SOCKS5"
	case mail.ProxyHTTP:
		return "HTTP CONNECT"
	}
	return "直连"
}

// proxySummary is the account-detail line: mode and endpoint, never
// credentials.
func proxySummary(set mail.Settings) string {
	switch set.ProxyMode {
	case mail.ProxyDirect:
		return "直连（不经全局代理）"
	case mail.ProxyCustom:
		return fmt.Sprintf("自定义 %s %s:%d", proxyKindLabel(set.Proxy.Kind),
			set.Proxy.Host, set.Proxy.Port)
	default:
		return "跟随全局代理"
	}
}

// accountProxySection is the per-account override in the account
// form: mode picker plus custom endpoint fields.
func (s *uiState) accountProxySection(c *gui.Context) {
	field(c, "代理", func() {
		gui.Row(c).Gap(6).Wrap().Children(func() {
			for _, option := range []struct {
				label string
				mode  mail.ProxyMode
			}{{"跟随全局", mail.ProxyInherit}, {"直连", mail.ProxyDirect},
				{"自定义", mail.ProxyCustom}} {
				option := option
				label := option.label
				style := components.ButtonGhost
				if s.proxyMode == option.mode {
					label += "（已选）"
					style = components.ButtonSecondary
				}
				if components.Button(c, label, style).Clicked() {
					s.proxyMode = option.mode
					if option.mode == mail.ProxyCustom && s.accountProxy.kind == "" {
						s.accountProxy.kind = mail.ProxySOCKS5
						if s.accountProxy.port == "" {
							s.accountProxy.port = "1080"
						}
					}
				}
			}
		})
	})
	if s.proxyMode == mail.ProxyCustom {
		field(c, "自定义代理类型", func() {
			proxyKindPicker(c, &s.accountProxy.kind, false)
		})
		proxyFields(c, &s.accountProxy)
		gui.Text(c, "「连接测试」与保存时的测试都经此代理；代理失败不会回退直连。").
			FontSize(fontMeta).TextColor(c.Theme().TextMuted)
	}
}
