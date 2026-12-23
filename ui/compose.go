package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo"
	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/mailbox"
)

// defaultComposeAccount is the current view's account, else the first.
func (s *uiState) defaultComposeAccount() int64 {
	if s.viewAccountID != 0 {
		return s.viewAccountID
	}
	if len(s.accounts) > 0 {
		return s.accounts[0].Account.ID
	}
	return 0
}

func (s *uiState) openCompose(input mailbox.DraftInput) {
	if input.AccountID == 0 {
		input.AccountID = s.defaultComposeAccount()
	}
	s.composeOpen = true
	s.composeModal = true
	s.cConfirmClose = false
	s.cDraftID = input.ID
	s.cAccountID = input.AccountID
	s.cFromEmail = ""
	if v := s.accountView(input.AccountID); v != nil {
		s.cFromEmail = v.Account.Settings.Email
	}
	s.cTo, s.cCc, s.cBcc = input.To, input.Cc, input.Bcc
	s.cSubject, s.cBody = input.Subject, input.Body
	s.cInReplyTo, s.cReferences = input.InReplyTo, input.References
	s.cAttachments = append([]mailbox.DraftAttachment(nil), input.Attachments...)
	s.cAttachPath, s.cErr = "", ""
	s.cSnapshot = s.composeSnapshot()
	s.cDirtySince = time.Time{}
	s.cSending, s.cSaving = false, false
	s.cSaveAgain, s.cSaveAnnounce, s.cSendAfterSave = false, false, false
	s.cGen++
}

// openReply ensures the body is present (for quoting), then opens the
// compose panel as a reply from the message's own account.
func (s *uiState) openReply(m *mailbox.Message, all bool) {
	s.runAsync(func() {
		fresh, _ := s.app.Mailbox.EnsureBody(context.Background(), m.ID)
		apply := func() {
			s.openCompose(s.app.Mailbox.ReplyInput(fresh, all))
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) openForward(m *mailbox.Message) {
	s.runAsync(func() {
		fresh, _ := s.app.Mailbox.EnsureBody(context.Background(), m.ID)
		input, note := s.app.Mailbox.ForwardInput(context.Background(), fresh)
		apply := func() {
			s.openCompose(input)
			if note != "" {
				s.cErr = note
			}
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// openRemoteDraft opens a Drafts-folder message (e.g. created by
// another client) in the editor, linked to its server copy so
// saving replaces that copy instead of forking a duplicate.
func (s *uiState) openRemoteDraft(m *mailbox.Message) {
	s.runAsync(func() {
		input, note, err := s.app.Mailbox.OpenRemoteDraft(context.Background(), m.ID)
		apply := func() {
			if err != nil {
				s.note = "打开草稿失败：" + err.Error()
				return
			}
			s.openCompose(input)
			if note != "" {
				s.cErr = note
			}
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) composeSnapshot() string {
	parts := []string{s.cFromEmail, s.cTo, s.cCc, s.cBcc, s.cSubject, s.cBody}
	for _, att := range s.cAttachments {
		parts = append(parts, att.Filename, att.StoragePath)
	}
	return strings.Join(parts, "\x00")
}

func (s *uiState) composeInput() mailbox.DraftInput {
	// The From selector is authoritative for the sending account.
	for _, v := range s.accounts {
		if v.Account.Settings.Email == s.cFromEmail {
			s.cAccountID = v.Account.ID
		}
	}
	return mailbox.DraftInput{
		ID: s.cDraftID, AccountID: s.cAccountID,
		To: s.cTo, Cc: s.cCc, Bcc: s.cBcc,
		Subject: s.cSubject, Body: s.cBody,
		InReplyTo: s.cInReplyTo, References: s.cReferences,
		Attachments: s.cAttachments,
	}
}

func (s *uiState) composeDirty() bool {
	return s.composeSnapshot() != s.cSnapshot
}

// maybeAutosave saves the draft locally (and best-effort to Drafts)
// after a few idle seconds of editing. Frame-driven: typing redraws.
func (s *uiState) maybeAutosave() {
	if s.cSending {
		return // sending owns the panel; no draft may appear after it
	}
	if !s.composeDirty() {
		s.cDirtySince = time.Time{}
		return
	}
	if s.cDirtySince.IsZero() {
		s.cDirtySince = time.Now()
		return
	}
	if time.Since(s.cDirtySince) < 3*time.Second {
		return
	}
	s.saveDraft(false)
}

func (s *uiState) saveDraft(announce bool) {
	if s.cSending {
		return
	}
	if s.cSaving {
		// One save in flight: remember to save again once its draft
		// ID lands, instead of creating a second draft with ID 0.
		s.cSaveAgain = true
		s.cSaveAnnounce = s.cSaveAnnounce || announce
		return
	}
	s.cSaving = true
	gen := s.cGen
	input := s.composeInput()
	s.cSnapshot = s.composeSnapshot()
	s.cDirtySince = time.Time{}
	s.runAsync(func() {
		draft, err := s.app.Mailbox.SaveDraft(context.Background(), input)
		apply := func() {
			if gen != s.cGen {
				return // panel reopened for another mail meanwhile
			}
			s.cSaving = false
			if err != nil {
				s.cErr = "草稿保存失败：" + err.Error()
			} else {
				s.cDraftID = draft.ID
				if announce {
					if draft.Dirty {
						s.note = "草稿已存本地，联网后同步到草稿箱"
					} else {
						s.note = "草稿已保存并同步"
					}
				}
				s.refresh()
			}
			if s.cSendAfterSave {
				// Send was clicked mid-save: now the draft ID is
				// known, so the send links (and later deletes) the
				// one true draft instead of leaving a residual.
				s.cSendAfterSave = false
				s.cSaveAgain = false
				s.doSend()
				return
			}
			if s.cSaveAgain {
				again, announceAgain := s.cSaveAgain, s.cSaveAnnounce
				s.cSaveAgain, s.cSaveAnnounce = false, false
				if again && !s.cSending {
					// Even if the panel closed meanwhile: the
					// deferred save carries the latest edits.
					s.saveDraft(announceAgain)
				}
			}
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// sendCompose queues the mail exactly once: the busy guard is taken
// synchronously on the first click (and the panel's buttons disable),
// so a double-click cannot enqueue a second copy. If an autosave is
// still in flight, the send waits for its draft ID.
func (s *uiState) sendCompose() {
	if s.cSending || !s.composeOpen {
		return
	}
	s.cSending = true
	s.cErr = ""
	if s.cSaving {
		s.cSendAfterSave = true
		return
	}
	s.doSend()
}

func (s *uiState) doSend() {
	gen := s.cGen
	input := s.composeInput()
	s.runAsync(func() {
		item, err := s.app.Mailbox.QueueSend(context.Background(), input)
		if err == nil {
			// Drive one delivery pass now; the engine ticker owns
			// backoff retries. ClaimOutbox prevents double-send if
			// the background loop races us.
			_ = s.app.Mailbox.ProcessOutbox(context.Background())
			item, _ = s.app.Mailbox.OutboxItem(context.Background(), item.ID)
		}
		apply := func() {
			if gen != s.cGen {
				return
			}
			if err != nil {
				s.cSending = false
				s.cErr = err.Error()
				return
			}
			// Modal closes and cSending stays taken until the next
			// openCompose, so a late second click queues nothing.
			s.composeOpen = false
			s.composeModal = false
			s.cConfirmClose = false
			switch item.State {
			case mailbox.OutboxSent:
				s.note = "已发送"
				if !item.SentAppended {
					s.note = "已发送，保存到已发送待重试（见发件箱）"
				}
			case mailbox.OutboxUncertain:
				s.note = "发送中断，投递不确定，已进发件箱待确认"
				s.showOutbox = true
			case mailbox.OutboxFailed:
				s.note = "发送失败，已进发件箱：" + item.LastError
				s.showOutbox = true
			default:
				s.note = "已进发件箱队列"
			}
			s.refresh()
		}
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

func (s *uiState) addAttachmentPath(path string) {
	att, err := s.app.Mailbox.AddComposeAttachment(strings.TrimSpace(path))
	if err != nil {
		s.cErr = err.Error()
		return
	}
	s.cAttachments = append(s.cAttachments, att)
	s.cAttachPath = ""
	s.cErr = ""
}

func (s *uiState) pickAttachments() {
	if s.win == nil {
		s.cErr = "请填写附件路径后点添加"
		return
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: s.win, Title: "选择附件", Multiple: true,
		})
		if err != nil || len(paths) == 0 {
			return
		}
		s.win.Update(func() {
			for _, path := range paths {
				s.addAttachmentPath(path)
			}
		})
	}()
}

// requestCloseCompose handles every close path (button, backdrop,
// Esc): unsaved edits get an in-modal confirmation instead of being
// silently dropped or silently saved. Sending blocks closing.
func (s *uiState) requestCloseCompose() {
	if s.cSending {
		s.composeModal = true // a send is in flight; stay open
		return
	}
	if s.composeDirty() {
		s.cConfirmClose = true
		s.composeModal = true
		return
	}
	s.closeCompose()
}

func (s *uiState) closeCompose() {
	s.composeOpen = false
	s.composeModal = false
	s.cConfirmClose = false
	s.refresh()
}

// composeModalView is the centered compose dialog (P12, docs/06):
// reply/forward/draft editing all land here. Width caps at 820,
// height follows the window so the body area stays tall; narrow
// windows shrink instead of overflowing.
func (s *uiState) composeModalView(c *gui.Context, width, height float32) {
	if !s.composeOpen {
		return
	}
	if !s.composeModal {
		// Dismissed via backdrop/Esc: route through the same
		// confirmation as the close button.
		s.requestCloseCompose()
		if !s.composeOpen {
			return
		}
	}
	t := c.Theme()
	s.maybeAutosave()
	gui.Modal(c, &s.composeModal, func() {
		panelW := float32(820)
		if width > 0 && width-48 < panelW {
			panelW = width - 48
		}
		if panelW < 300 {
			panelW = 300
		}
		panelH := float32(720)
		if height > 0 && height-64 < panelH {
			panelH = height - 64
		}
		if panelH < 420 {
			panelH = 420
		}
		gui.Column(c).Width(panelW).Height(panelH).Padding(16).Radius(12).Gap(8).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(8).Children(func() {
				icon(c, iconPen, 16, t.TextMuted)
				gui.Text(c, "写邮件").FontSize(fontTitle).Bold().Grow(1)
				if s.composeDirty() {
					gui.Text(c, "未保存").FontSize(fontMeta).TextColor(t.TextMuted)
				} else if s.cDraftID != 0 {
					gui.Text(c, "草稿已保存").FontSize(fontMeta).TextColor(t.TextMuted)
				}
				if iconButton(c, iconX, "关闭", components.ButtonGhost).
					Disabled(s.cSending).Clicked() {
					s.requestCloseCompose()
				}
			})
			if s.cConfirmClose {
				gui.Column(c).FillWidth().Padding(8, 12).Radius(8).Gap(8).
					Background(t.Background.Mix(t.Accent, 0.07)).Children(func() {
					gui.Text(c, "有未保存的修改，关闭前如何处理？").Bold()
					gui.Text(c, "放弃只丢弃未保存的修改，已自动保存的草稿会保留。").
						FontSize(fontMeta).TextColor(t.TextMuted)
					gui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
						if components.Button(c, "保存草稿并关闭", components.ButtonGhost).Clicked() {
							s.saveDraft(false)
							s.closeCompose()
						}
						if components.Button(c, "放弃修改", components.ButtonGhost).Clicked() {
							s.closeCompose()
						}
						if components.Button(c, "继续编辑", components.ButtonGhost).Clicked() {
							s.cConfirmClose = false
						}
					})
				})
			}
			gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
				gui.Text(c, "发件人").Width(52).FontSize(fontMeta).TextColor(t.TextMuted)
				emails := make([]string, 0, len(s.accounts))
				for _, v := range s.accounts {
					emails = append(emails, v.Account.Settings.Email)
				}
				sel := components.Select(c, &s.cFromEmail)
				sel.Trigger.Label("发件人")
				sel.Trigger.Children(func() { components.Text(c, s.cFromEmail).SingleLine() })
				sel.Popup(func(panel gui.Element) {
					for _, email := range emails {
						item := sel.Item(email)
						item.Children(func() { components.Text(c, email).SingleLine() })
					}
				})
			})
			composeField(c, "收件人", &s.cTo, "a@example.com, b@example.com")
			composeField(c, "抄送", &s.cCc, "")
			composeField(c, "密送", &s.cBcc, "")
			composeField(c, "主题", &s.cSubject, "")
			gui.Row(c).FillWidth().Grow(1).Gap(8).Children(func() {
				gui.Text(c, "正文").Width(52).FontSize(fontMeta).TextColor(t.TextMuted)
				components.TextBox(c, &s.cBody, components.TextBoxOptions{Multiline: true}).
					Grow(1).FillHeight()
			})
			if len(s.cAttachments) > 0 {
				var total int64
				gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Wrap().Children(func() {
					for i, att := range s.cAttachments {
						i, att := i, att
						total += att.Size
						gui.Row(c).Key(fmt.Sprintf("catt-%d", i)).Padding(4, 8).Radius(6).
							Gap(6).Background(t.Background).AlignItems(gui.Center).Children(func() {
							icon(c, iconClip, 13, t.TextMuted)
							gui.Text(c, att.Filename+" · "+fmtSize(att.Size)).FontSize(fontMeta)
							if iconButton(c, iconX, "移除附件", components.ButtonGhost).Clicked() {
								s.cAttachments = append(s.cAttachments[:i], s.cAttachments[i+1:]...)
							}
						})
					}
					gui.Text(c, "共 "+fmtSize(total)).FontSize(fontMeta).TextColor(t.TextMuted)
				})
			}
			if s.cErr != "" {
				gui.Text(c, s.cErr).FontSize(fontMeta).TextColor(t.Danger)
			}
			gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Wrap().Children(func() {
				components.TextBox(c, &s.cAttachPath, components.TextBoxOptions{}).
					Width(240).Placeholder("附件路径（或点选择）")
				if components.Button(c, "添加附件", components.ButtonGhost).Clicked() {
					if strings.TrimSpace(s.cAttachPath) != "" {
						s.addAttachmentPath(s.cAttachPath)
					} else {
						s.pickAttachments()
					}
				}
				gui.Spacer(c)
				if components.Button(c, "存草稿", components.ButtonGhost).Disabled(s.cSending).Clicked() {
					s.saveDraft(true)
				}
				sendLabel := "发送"
				if s.cSending {
					sendLabel = "发送中…"
				}
				if components.Button(c, sendLabel, components.ButtonPrimary).Disabled(s.cSending).Clicked() {
					s.sendCompose()
				}
			})
		})
	})
}

func composeField(c *gui.Context, label string, value *string, placeholder string) {
	t := c.Theme()
	gui.Row(c).FillWidth().Gap(8).AlignItems(gui.Center).Children(func() {
		gui.Text(c, label).Width(52).FontSize(fontMeta).TextColor(t.TextMuted)
		components.TextBox(c, value, components.TextBoxOptions{}).
			Grow(1).Placeholder(placeholder)
	})
}

// isDraftsView reports whether the list is showing a Drafts folder.
func (s *uiState) isDraftsView() bool {
	if s.viewAccountID == 0 {
		return s.selectedSpec == mail.SpecialDrafts
	}
	for _, f := range s.folders {
		if f.ID == s.selectedFold {
			return f.Folder.Special == mail.SpecialDrafts
		}
	}
	return false
}

// draftRows lists local drafts atop the Drafts folder; click to edit.
func (s *uiState) draftRows(c *gui.Context) {
	t := c.Theme()
	gui.Column(c).FillWidth().Padding(4, 16, 8, 16).Gap(6).Children(func() {
		gui.Text(c, "本地草稿").FontSize(fontMeta).Bold().TextColor(t.TextMuted)
		for _, draft := range s.drafts {
			draft := draft
			row := gui.Row(c).Key(fmt.Sprintf("draft-%d", draft.ID)).FillWidth().
				Padding(8, 8).Radius(6).Gap(8).AlignItems(gui.Center).
				Focusable().Cursor(gui.CursorPointer)
			if row.Hovered() {
				row.Background(t.SurfaceHover)
			}
			row.Children(func() {
				gui.Column(c).Grow(1).Gap(0).Children(func() {
					subject := draft.Subject
					if subject == "" {
						subject = "（无主题）"
					}
					gui.Row(c).Gap(6).AlignItems(gui.Center).Children(func() {
						icon(c, iconDraft, 16, t.TextMuted)
						gui.Text(c, subject).SingleLine()
					})
					sub := draft.To
					if draft.Dirty {
						sub += " · 待同步"
					}
					gui.Text(c, sub).FontSize(fontMeta).TextColor(t.TextMuted).SingleLine()
				})
				gui.Text(c, fmtTime(draft.UpdatedAt)).FontSize(fontMeta).TextColor(t.TextMuted)
			})
			if row.Clicked() {
				s.openCompose(mailbox.DraftInput{
					ID: draft.ID, AccountID: draft.AccountID,
					To: draft.To, Cc: draft.Cc, Bcc: draft.Bcc,
					Subject: draft.Subject, Body: draft.Body,
					InReplyTo: draft.InReplyTo, References: draft.References,
					Attachments: draft.Attachments,
				})
			}
		}
	})
}

// outboxRow is the rail entry with the pending badge.
func (s *uiState) outboxRow(c *gui.Context, narrow bool) {
	t := c.Theme()
	pending := s.app.Mailbox.OutboxPending()
	row := centerRailRow(gui.Row(c).Key("outbox-row").FillWidth().Padding(6, 8).Radius(6).
		Gap(8).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer).Label("发件箱"), narrow, 6)
	if narrow {
		row.Tooltip("发件箱")
	}
	if s.showOutbox {
		row.Background(t.Background.Mix(t.Accent, selectedMix))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		icon(c, iconOutbox, 16, t.TextMuted)
		if narrow && pending > 0 {
			railDot(c, false)
		}
		if !narrow {
			label := gui.Text(c, "发件箱").Grow(1).SingleLine()
			if s.showOutbox {
				label.Bold()
			}
			if pending > 0 {
				countBadge(c, pending, false)
			}
		}
	})
	if row.Clicked() {
		s.showOutbox = true
		s.showPending = false
		s.pendingDelete = 0
		s.refresh()
	}
}

func outboxStateLabel(item mailbox.OutboxItem) string {
	switch item.State {
	case mailbox.OutboxQueued:
		return "排队中"
	case mailbox.OutboxSending:
		return "发送中…"
	case mailbox.OutboxFailed:
		if item.NextRetryAt > 0 {
			return "失败 · " + fmtTime(item.NextRetryAt) + " 自动重试"
		}
		return "失败 · 待手动重试"
	case mailbox.OutboxUncertain:
		return "投递不确定 · 待确认"
	case mailbox.OutboxSent:
		return "已发送 · 已发送副本待保存"
	}
	return string(item.State)
}

// outboxPane lists pending items with state, error and actions.
func (s *uiState) outboxPane(c *gui.Context) {
	t := c.Theme()
	if len(s.outbox) == 0 {
		gui.Column(c).Padding(20, 16).Gap(6).Children(func() {
			gui.Text(c, "发件箱是空的").Bold()
			gui.Text(c, "发送失败或离线排队的邮件会出现在这里，不会自动重复发送。").
				FontSize(fontMeta).TextColor(t.TextMuted)
		})
		return
	}
	gui.Scroll(c).Grow(1).FillWidth().Children(func() {
		gui.Column(c).FillWidth().Padding(8, 16).Gap(8).Children(func() {
			for _, item := range s.outbox {
				item := item
				gui.Column(c).Key(fmt.Sprintf("outbox-%d", item.ID)).FillWidth().
					Padding(8, 0).Gap(4).Children(func() {
					hairline(c)
					subject := item.Subject
					if subject == "" {
						subject = "（无主题）"
					}
					gui.Text(c, subject).Bold().SingleLine()
					gui.Text(c, item.Recipients).FontSize(fontMeta).
						TextColor(t.TextMuted).SingleLine()
					gui.Text(c, outboxStateLabel(item)).FontSize(fontMeta)
					if item.LastError != "" {
						gui.Text(c, item.LastError).FontSize(fontMeta).TextColor(t.Danger)
					}
					gui.Row(c).Gap(6).Children(func() {
						if item.State == mailbox.OutboxFailed ||
							item.State == mailbox.OutboxUncertain {
							if s.confirmRetry == item.ID {
								gui.Text(c, "可能重复投递，确认重试？").FontSize(fontMeta)
								if components.Button(c, "确认重试", components.ButtonGhost).Clicked() {
									s.confirmRetry = 0
									s.retryOutbox(item.ID)
								}
								if components.Button(c, "取消", components.ButtonGhost).Clicked() {
									s.confirmRetry = 0
								}
							} else if components.Button(c, "重试", components.ButtonGhost).Clicked() {
								if item.State == mailbox.OutboxUncertain {
									s.confirmRetry = item.ID
								} else {
									s.retryOutbox(item.ID)
								}
							}
						}
						if item.State != mailbox.OutboxSending {
							if components.Button(c, "删除", components.ButtonGhost).Clicked() {
								_ = s.app.Mailbox.DiscardOutbox(context.Background(), item.ID)
								s.refresh()
							}
						}
					})
				})
			}
		})
	})
}

func (s *uiState) retryOutbox(id int64) {
	s.runAsync(func() {
		_ = s.app.Mailbox.RetryOutbox(context.Background(), id)
		_ = s.app.Mailbox.ProcessOutbox(context.Background())
		apply := func() { s.refresh() }
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}
