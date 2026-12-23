package ui

import (
	"context"
	"fmt"

	gui "github.com/egoist/mygo/ui"
	components "github.com/oneo-me/onevra/source/components"

	"github.com/learningdog1/mailprune/internal/mail"
	"github.com/learningdog1/mailprune/internal/mailbox"
)

// doOp runs one local operation (optimistic, queued for replay) and
// refreshes; the note says plainly that sync happens when online.
func (s *uiState) doOp(note string, fn func() error) {
	if err := fn(); err != nil {
		s.note = "操作失败：" + err.Error()
		return
	}
	s.note = note + "（已保存，联网后同步）"
	s.refresh()
}

func (s *uiState) checkedIDs() []int64 {
	ids := []int64{}
	for _, m := range s.messages {
		if s.checked[m.ID] {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// bulkBar is the multi-select toolbar above the list: count and
// mark-read stay visible, the rest lives in the 更多 overflow menu
// so the bar never overflows the list pane (P11).
func (s *uiState) bulkBar(c *gui.Context) {
	t := c.Theme()
	ids := s.checkedIDs()
	gui.Column(c).FillWidth().Padding(0, 16, 8, 16).Gap(6).Children(func() {
		gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
			gui.Text(c, fmt.Sprintf("已选 %d 封", len(ids))).FontSize(fontMeta).
				TextColor(t.TextMuted).Grow(1)
			if components.Button(c, "已读", components.ButtonGhost).Clicked() && len(ids) > 0 {
				s.doOp("已标记已读", func() error {
					return s.app.Mailbox.MarkSeen(context.Background(), ids, true)
				})
			}
			more := iconButton(c, iconMore, "批量操作", components.ButtonGhost)
			more.PopoverMenuButton(func(m *gui.Menu) {
				if m.Item("未读").Disabled(len(ids) == 0).Chosen() {
					s.doOp("已标记未读", func() error {
						return s.app.Mailbox.MarkSeen(context.Background(), ids, false)
					})
				}
				if m.Item("星标").Disabled(len(ids) == 0).Chosen() {
					s.doOp("已星标", func() error {
						return s.app.Mailbox.SetFlagged(context.Background(), ids, true)
					})
				}
				if m.Item("归档所选").Disabled(len(ids) == 0).Chosen() {
					s.doOp("已归档", func() error {
						return s.app.Mailbox.ArchiveMessages(context.Background(), ids)
					})
					s.checked = map[int64]bool{}
				}
				if s.viewAccountID != 0 {
					if m.Item("移动到…").Disabled(len(ids) == 0).Chosen() {
						s.showBulkMove = true
					}
				}
				m.Separator()
				if m.Item("删除所选").Danger().Disabled(len(ids) == 0).Chosen() {
					s.requestDelete(ids)
				}
			}, gui.PopoverMenuButtonOptions{At: gui.AnchorBottomEnd, Self: gui.AnchorTopEnd})
		})
		if s.viewAccountID != 0 && len(ids) > 0 && s.showBulkMove {
			gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
				icon(c, iconMove, 16, t.TextMuted)
				gui.Text(c, "移动到").FontSize(fontMeta).TextColor(t.TextMuted)
				s.moveDropdown(c, &s.bulkMoveChoice, s.folders, 0, func(f mailbox.Folder) {
					s.doOp("已移动", func() error {
						return s.app.Mailbox.MoveMessages(
							context.Background(), ids, f.Folder.Name)
					})
					s.checked = map[int64]bool{}
					s.showBulkMove = false
				})
			})
		}
	})
}

// detailOps is the operation row under the detail header: seen/star
// stay visible, reply-all/forward/archive/move/delete live in the
// 更多 overflow menu (P11). Delete confirms in a modal (P19).
func (s *uiState) detailOps(c *gui.Context, m *mailbox.Message) {
	gui.Column(c).FillWidth().Gap(6).Children(func() {
		gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Wrap().Children(func() {
			seenLabel := "标为已读"
			if m.Message.Seen {
				seenLabel = "标为未读"
			}
			if components.Button(c, seenLabel, components.ButtonGhost).Clicked() {
				s.doOp("已更新已读状态", func() error {
					return s.app.Mailbox.MarkSeen(context.Background(),
						[]int64{m.ID}, !m.Message.Seen)
				})
			}
			starIcon, starLabel := iconStar, "星标"
			if m.Message.Flagged {
				starIcon, starLabel = iconStarFill, "取消星标"
			}
			if iconButton(c, starIcon, starLabel, components.ButtonGhost).Clicked() {
				s.doOp("已更新星标", func() error {
					return s.app.Mailbox.SetFlagged(context.Background(),
						[]int64{m.ID}, !m.Message.Flagged)
				})
			}
			more := iconButton(c, iconMore, "更多操作", components.ButtonGhost)
			more.PopoverMenuButton(func(menu *gui.Menu) {
				if menu.Item("全部回复").Chosen() {
					s.openReply(m, true)
				}
				if menu.Item("转发").Chosen() {
					s.openForward(m)
				}
				menu.Separator()
				if m.FolderSpecial != mail.SpecialArchive {
					if menu.Item("归档").Chosen() {
						s.doOp("已归档", func() error {
							return s.app.Mailbox.ArchiveMessages(
								context.Background(), []int64{m.ID})
						})
					}
				}
				if len(s.moveTargets) > 0 {
					if menu.Item("移动到…").Chosen() {
						s.showMovePicker = true
					}
				}
				plainLabel := "纯文本视图"
				if s.plainText {
					plainLabel = "富文本视图"
				}
				if menu.Item(plainLabel).Checked(s.plainText).Chosen() {
					s.plainText = !s.plainText
				}
				menu.Separator()
				deleteLabel := "删除"
				if m.FolderSpecial == mail.SpecialTrash {
					deleteLabel = "彻底删除"
				}
				if menu.Item(deleteLabel).Danger().Chosen() {
					s.requestDelete([]int64{m.ID})
				}
			}, gui.PopoverMenuButtonOptions{At: gui.AnchorBottomEnd, Self: gui.AnchorTopEnd})
		})
		if s.showMovePicker && len(s.moveTargets) > 0 {
			t := c.Theme()
			gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
				icon(c, iconMove, 16, t.TextMuted)
				gui.Text(c, "移动到").FontSize(fontMeta).TextColor(t.TextMuted)
				s.moveDropdown(c, &s.moveChoice, s.moveTargets, m.FolderID, func(f mailbox.Folder) {
					s.doOp("已移动到"+folderLabel(f, false), func() error {
						return s.app.Mailbox.MoveMessages(
							context.Background(), []int64{m.ID}, f.Folder.Name)
					})
					s.showMovePicker = false
				})
			})
		}
	})
}

// moveDropdown is the move-to folder picker: a select instead of a
// button per folder, so long folder lists never overflow the pane.
// Picking a folder runs onPick immediately and resets the choice.
func (s *uiState) moveDropdown(c *gui.Context, choice *string, folders []mailbox.Folder, excludeID int64, onPick func(mailbox.Folder)) {
	if *choice != "" {
		picked := *choice
		*choice = ""
		for _, f := range folders {
			if f.Folder.Name == picked && f.ID != excludeID {
				onPick(f)
				return
			}
		}
	}
	sel := components.Select(c, choice)
	sel.Trigger.Label("移动到文件夹")
	sel.Trigger.Children(func() {
		components.Text(c, "选择文件夹").SingleLine()
	})
	sel.Popup(func(panel gui.Element) {
		for _, f := range folders {
			if f.ID == excludeID {
				continue
			}
			item := sel.Item(f.Folder.Name)
			label := folderLabel(f, false)
			item.Children(func() { components.Text(c, label).SingleLine() })
		}
	})
}

// pendingRow is the rail entry for queued write-back operations.
func (s *uiState) pendingRow(c *gui.Context, narrow bool) {
	t := c.Theme()
	pending, conflict := s.app.Mailbox.PendingOpCounts()
	row := centerRailRow(gui.Row(c).Key("pending-row").FillWidth().Padding(6, 8).Radius(6).
		Gap(8).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer).Label("待同步"), narrow, 6)
	if narrow {
		row.Tooltip("待同步")
	}
	if s.showPending {
		row.Background(t.Background.Mix(t.Accent, selectedMix))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		icon(c, iconClock, 16, t.TextMuted)
		if narrow && conflict > 0 {
			railDot(c, true)
		} else if narrow && pending > 0 {
			railDot(c, false)
		}
		if !narrow {
			label := gui.Text(c, "待同步").Grow(1).SingleLine()
			if s.showPending {
				label.Bold()
			}
			if conflict > 0 {
				countBadge(c, conflict, true)
			}
			if pending > 0 {
				countBadge(c, pending, false)
			}
		}
	})
	if row.Clicked() {
		s.showPending = true
		s.showOutbox = false
		s.pendingDelete = 0
		s.refresh()
	}
}

func opLabel(op mailbox.PendingOp) string {
	switch op.Kind {
	case mail.OpMarkSeen:
		return "标为已读"
	case mail.OpMarkUnseen:
		return "标为未读"
	case mail.OpFlag:
		return "星标"
	case mail.OpUnflag:
		return "取消星标"
	case mail.OpMove:
		return "移动到 " + op.TargetFolder
	case mail.OpDelete:
		return "删除（进垃圾箱）"
	case mail.OpArchive:
		return "归档"
	case mail.OpPurge:
		return "彻底删除"
	}
	return string(op.Kind)
}

// pendingPane lists queued operations with honest state: pending
// backs off visibly, conflicts wait for retry or dismiss.
func (s *uiState) pendingPane(c *gui.Context) {
	t := c.Theme()
	if len(s.pendingOps) == 0 {
		gui.Column(c).Padding(20, 16).Gap(6).Children(func() {
			gui.Text(c, "没有待同步的操作").Bold()
			gui.Text(c, "离线做的已读/星标/移动/删除会出现在这里，联网后自动回放。").
				FontSize(fontMeta).TextColor(t.TextMuted)
		})
		return
	}
	gui.Scroll(c).Grow(1).FillWidth().Children(func() {
		gui.Column(c).FillWidth().Padding(8, 16).Gap(8).Children(func() {
			for _, op := range s.pendingOps {
				op := op
				gui.Column(c).Key(fmt.Sprintf("pending-%d", op.ID)).FillWidth().
					Padding(8, 0).Gap(4).Children(func() {
					hairline(c)
					subject := op.Subject
					if subject == "" {
						subject = "（无主题）"
					}
					gui.Text(c, opLabel(op)+" · "+subject).Bold().SingleLine()
					gui.Text(c, op.AccountEmail+" · "+op.FolderName).FontSize(fontMeta).
						TextColor(t.TextMuted).SingleLine()
					if op.State == mailbox.OpConflict {
						gui.Text(c, "冲突 · 待处理").FontSize(fontMeta).TextColor(t.Danger)
					} else {
						state := "待同步"
						if op.Attempts > 0 {
							state = fmt.Sprintf("待同步 · 已尝试 %d 次", op.Attempts)
						}
						gui.Text(c, state).FontSize(fontMeta)
					}
					if op.LastError != "" {
						gui.Text(c, op.LastError).FontSize(fontMeta).TextColor(t.Danger)
					}
					gui.Row(c).Gap(6).Children(func() {
						if components.Button(c, "重试", components.ButtonGhost).Clicked() {
							s.retryPendingOp(op)
						}
						dismiss := "取消操作"
						if op.State == mailbox.OpConflict {
							dismiss = "忽略冲突"
						}
						if components.Button(c, dismiss, components.ButtonGhost).Clicked() {
							_ = s.app.Mailbox.DismissPendingOp(context.Background(), op.ID)
							s.note = "已取消该操作，下次同步以服务器为准"
							s.refresh()
						}
					})
				})
			}
		})
	})
}

func (s *uiState) retryPendingOp(op mailbox.PendingOp) {
	s.runAsync(func() {
		_ = s.app.Mailbox.RetryPendingOp(context.Background(), op.ID)
		_ = s.app.Mailbox.ProcessPendingOps(context.Background(), op.AccountID)
		apply := func() { s.refresh() }
		if s.win != nil {
			s.win.Update(apply)
		} else {
			apply()
		}
	})
}

// requestDelete opens the delete confirmation modal (P19) for ids,
// counting how many already sit in trash (those expunge for good).
func (s *uiState) requestDelete(ids []int64) {
	if len(ids) == 0 {
		return
	}
	s.deleteIDs = append([]int64(nil), ids...)
	s.deleteTrash = 0
	want := map[int64]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for _, m := range s.messages {
		if want[m.ID] && m.FolderSpecial == mail.SpecialTrash {
			s.deleteTrash++
			delete(want, m.ID)
		}
	}
	if s.detail != nil && want[s.detail.ID] &&
		s.detail.FolderSpecial == mail.SpecialTrash {
		s.deleteTrash++
	}
	s.deleteModal = true
}

// deleteModalView is the centered delete confirmation (P19): detail,
// bulk and context-menu deletes all confirm here, stating the count
// and whether mail goes to trash or is expunged. Backdrop/Esc flips
// deleteModal off, which is exactly cancel.
func (s *uiState) deleteModalView(c *gui.Context, width float32) {
	if !s.deleteModal || len(s.deleteIDs) == 0 {
		return
	}
	t := c.Theme()
	n := len(s.deleteIDs)
	permanent := s.deleteTrash == n
	title := "删除邮件"
	confirmLabel := "确认删除"
	var body string
	switch {
	case permanent:
		title = "彻底删除邮件"
		confirmLabel = "彻底删除"
		body = fmt.Sprintf("将彻底删除 %d 封邮件，服务器上也一并清除，无法恢复。", n)
	case s.deleteTrash > 0:
		body = fmt.Sprintf("将删除 %d 封邮件：%d 封移到垃圾箱，%d 封已在垃圾箱内、将彻底删除且无法恢复。",
			n, n-s.deleteTrash, s.deleteTrash)
	default:
		body = fmt.Sprintf("将 %d 封邮件移到垃圾箱，联网后同步到服务器。", n)
	}
	gui.Modal(c, &s.deleteModal, func() {
		panelW := float32(420)
		if width > 0 && width-48 < panelW {
			panelW = width - 48
		}
		if panelW < 300 {
			panelW = 300
		}
		gui.Column(c).Width(panelW).Padding(16).Radius(12).Gap(12).
			Background(t.Surface).Border(1, t.Border).Children(func() {
			gui.Row(c).FillWidth().AlignItems(gui.Center).Gap(8).Children(func() {
				icon(c, iconTrash, 16, t.Danger)
				gui.Text(c, title).FontSize(fontTitle).Bold().Grow(1)
			})
			gui.Text(c, body).FontSize(fontBody).TextColor(t.TextMuted)
			gui.Row(c).FillWidth().Gap(8).Children(func() {
				gui.Spacer(c)
				if components.Button(c, "取消", components.ButtonGhost).Clicked() {
					s.deleteModal = false
					s.deleteIDs = nil
				}
				if components.Button(c, confirmLabel, components.ButtonGhost).Clicked() {
					ids := s.deleteIDs
					s.deleteModal = false
					s.deleteIDs = nil
					s.doOp("已删除", func() error {
						return s.app.Mailbox.DeleteMessages(context.Background(), ids)
					})
					for _, id := range ids {
						delete(s.checked, id)
					}
				}
			})
		})
	})
}

// messageContextMenu builds the right-click menu for a list row
// (P19). Multi-select semantics: right-clicking inside the checked
// set acts on the whole set; right-clicking an unchecked message
// acts on that message alone and leaves the checked set untouched.
func (s *uiState) messageContextMenu(menu *gui.Menu, m mailbox.Message) {
	// The builder runs as the menu opens (and again for the chosen
	// item): selecting here is how right-click selects the message,
	// since opening the menu consumes the secondary click itself.
	if s.selectedMsg != m.ID {
		s.selectMessage(m.ID)
	}
	ids := []int64{m.ID}
	setMode := false
	if s.multiSelect && s.checked[m.ID] {
		if checked := s.checkedIDs(); len(checked) > 0 {
			ids = checked
			setMode = len(ids) > 1
		}
	}
	if menu.Item("回复").Disabled(setMode).Chosen() {
		msg := m
		s.openReply(&msg, false)
	}
	menu.Separator()
	if setMode {
		if menu.Item("标为已读").Chosen() {
			s.doOp("已标记已读", func() error {
				return s.app.Mailbox.MarkSeen(context.Background(), ids, true)
			})
		}
		if menu.Item("标为未读").Chosen() {
			s.doOp("已标记未读", func() error {
				return s.app.Mailbox.MarkSeen(context.Background(), ids, false)
			})
		}
		if menu.Item("星标").Chosen() {
			s.doOp("已星标", func() error {
				return s.app.Mailbox.SetFlagged(context.Background(), ids, true)
			})
		}
	} else {
		seenLabel := "标为已读"
		if m.Message.Seen {
			seenLabel = "标为未读"
		}
		if menu.Item(seenLabel).Chosen() {
			s.doOp("已更新已读状态", func() error {
				return s.app.Mailbox.MarkSeen(context.Background(), ids, !m.Message.Seen)
			})
		}
		starLabel := "星标"
		if m.Message.Flagged {
			starLabel = "取消星标"
		}
		if menu.Item(starLabel).Chosen() {
			s.doOp("已更新星标", func() error {
				return s.app.Mailbox.SetFlagged(context.Background(), ids, !m.Message.Flagged)
			})
		}
	}
	if setMode || m.FolderSpecial != mail.SpecialArchive {
		archiveLabel := "归档"
		if setMode {
			archiveLabel = "归档所选"
		}
		if menu.Item(archiveLabel).Chosen() {
			s.doOp("已归档", func() error {
				return s.app.Mailbox.ArchiveMessages(context.Background(), ids)
			})
			if setMode {
				s.checked = map[int64]bool{}
			}
		}
	}
	// Move: same-account targets only (cross-account move is not
	// supported); a mixed-account checked set says so, disabled.
	sameAccount := true
	if setMode {
		want := map[int64]bool{}
		for _, id := range ids {
			want[id] = true
		}
		for _, other := range s.messages {
			if want[other.ID] && other.AccountID != m.AccountID {
				sameAccount = false
			}
		}
	}
	if !sameAccount {
		menu.Item("移动到（跨账号不支持）").Disabled(true)
	} else if folders := s.ctxMoveTargets(m.AccountID); len(folders) > 0 {
		menu.Submenu("移动到", func(sub *gui.Menu) {
			for _, f := range folders {
				if !setMode && f.ID == m.FolderID {
					continue
				}
				f := f
				if sub.Item(folderLabel(f, false)).Chosen() {
					s.doOp("已移动到"+folderLabel(f, false), func() error {
						return s.app.Mailbox.MoveMessages(
							context.Background(), ids, f.Folder.Name)
					})
					if setMode {
						s.checked = map[int64]bool{}
					}
				}
			}
		})
	}
	menu.Separator()
	deleteLabel := "删除"
	if setMode {
		deleteLabel = "删除所选"
	} else if m.FolderSpecial == mail.SpecialTrash {
		deleteLabel = "彻底删除"
	}
	if menu.Item(deleteLabel).Danger().Chosen() {
		s.requestDelete(ids)
	}
}

// ctxMoveTargets returns the account's folders for the context-menu
// move submenu, cached per account (the menu builder runs on open
// and again for the chosen item).
func (s *uiState) ctxMoveTargets(accountID int64) []mailbox.Folder {
	if s.ctxMoveFor == accountID && s.ctxMoveFolders != nil {
		return s.ctxMoveFolders
	}
	folders, err := s.app.Mailbox.Folders(context.Background(), accountID)
	if err != nil {
		return nil
	}
	s.ctxMoveFolders = folders
	s.ctxMoveFor = accountID
	return folders
}
