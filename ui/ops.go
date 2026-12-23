package ui

import (
	"context"
	"fmt"
	"strconv"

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
	s.confirmMsgDelete = 0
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
			gui.Text(c, fmt.Sprintf("已选 %d 封", len(ids))).FontSize(12).
				TextColor(t.TextMuted).Grow(1)
			if components.Button(c, "已读", components.ButtonSecondary).Clicked() && len(ids) > 0 {
				s.doOp("已标记已读", func() error {
					return s.app.Mailbox.MarkSeen(context.Background(), ids, true)
				})
			}
			more := iconButton(c, iconMore, "批量操作", components.ButtonSecondary)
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
					s.doOp("已删除", func() error {
						return s.app.Mailbox.DeleteMessages(context.Background(), ids)
					})
					s.checked = map[int64]bool{}
				}
			}, gui.PopoverMenuButtonOptions{At: gui.AnchorBottomEnd, Self: gui.AnchorTopEnd})
		})
		if s.viewAccountID != 0 && len(ids) > 0 && s.showBulkMove {
			gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
				icon(c, iconMove, 14, t.TextMuted)
				gui.Text(c, "移动到").FontSize(12).TextColor(t.TextMuted)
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
// 更多 overflow menu (P11). Delete stays two-step inline.
func (s *uiState) detailOps(c *gui.Context, m *mailbox.Message) {
	gui.Column(c).FillWidth().Gap(6).Children(func() {
		gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Wrap().Children(func() {
			seenLabel := "标为已读"
			if m.Message.Seen {
				seenLabel = "标为未读"
			}
			if components.Button(c, seenLabel, components.ButtonSecondary).Clicked() {
				s.doOp("已更新已读状态", func() error {
					return s.app.Mailbox.MarkSeen(context.Background(),
						[]int64{m.ID}, !m.Message.Seen)
				})
			}
			starIcon, starLabel := iconStar, "星标"
			if m.Message.Flagged {
				starIcon, starLabel = iconStarFill, "取消星标"
			}
			if iconButton(c, starIcon, starLabel, components.ButtonSecondary).Clicked() {
				s.doOp("已更新星标", func() error {
					return s.app.Mailbox.SetFlagged(context.Background(),
						[]int64{m.ID}, !m.Message.Flagged)
				})
			}
			more := iconButton(c, iconMore, "更多操作", components.ButtonSecondary)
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
					s.confirmMsgDelete = m.ID
				}
			}, gui.PopoverMenuButtonOptions{At: gui.AnchorBottomEnd, Self: gui.AnchorTopEnd})
			if s.confirmMsgDelete == m.ID {
				gui.Text(c, "确认删除？").FontSize(12)
				if components.Button(c, "确认删除", components.ButtonPrimary).Clicked() {
					s.doOp("已删除", func() error {
						return s.app.Mailbox.DeleteMessages(
							context.Background(), []int64{m.ID})
					})
				}
				if components.Button(c, "取消", components.ButtonSecondary).Clicked() {
					s.confirmMsgDelete = 0
				}
			}
		})
		if s.showMovePicker && len(s.moveTargets) > 0 {
			t := c.Theme()
			gui.Row(c).FillWidth().Gap(6).AlignItems(gui.Center).Children(func() {
				icon(c, iconMove, 14, t.TextMuted)
				gui.Text(c, "移动到").FontSize(12).TextColor(t.TextMuted)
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
	row := gui.Row(c).Key("pending-row").FillWidth().Padding(7, 10).Radius(8).
		Gap(9).AlignItems(gui.Center).Focusable().Cursor(gui.CursorPointer)
	if s.showPending {
		row.Background(t.Background.Mix(t.Accent, 0.12))
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		icon(c, iconClock, 16, t.TextMuted)
		if !narrow {
			label := gui.Text(c, "待同步").Grow(1).SingleLine()
			if s.showPending {
				label.Bold()
			}
			if conflict > 0 {
				gui.Box(c).Padding(1, 7).Radius(9).Background(t.Danger).Children(func() {
					gui.Text(c, strconv.Itoa(conflict)).FontSize(10).Bold().
						TextColor(t.AccentText)
				})
			}
			if pending > 0 {
				gui.Box(c).Padding(1, 7).Radius(9).Background(t.Accent).Children(func() {
					gui.Text(c, strconv.Itoa(pending)).FontSize(10).Bold().
						TextColor(t.AccentText)
				})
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
				FontSize(12).TextColor(t.TextMuted)
		})
		return
	}
	gui.Scroll(c).Grow(1).FillWidth().Children(func() {
		gui.Column(c).FillWidth().Padding(8, 16).Gap(10).Children(func() {
			for _, op := range s.pendingOps {
				op := op
				gui.Column(c).Key(fmt.Sprintf("pending-%d", op.ID)).FillWidth().
					Padding(10, 12).Radius(10).Gap(4).Background(t.Background).
					Border(1, t.Border).Children(func() {
					subject := op.Subject
					if subject == "" {
						subject = "（无主题）"
					}
					gui.Text(c, opLabel(op)+" · "+subject).Bold().SingleLine()
					gui.Text(c, op.AccountEmail+" · "+op.FolderName).FontSize(12).
						TextColor(t.TextMuted).SingleLine()
					if op.State == mailbox.OpConflict {
						gui.Text(c, "冲突 · 待处理").FontSize(12).TextColor(t.Danger)
					} else {
						state := "待同步"
						if op.Attempts > 0 {
							state = fmt.Sprintf("待同步 · 已尝试 %d 次", op.Attempts)
						}
						gui.Text(c, state).FontSize(12)
					}
					if op.LastError != "" {
						gui.Text(c, op.LastError).FontSize(11).TextColor(t.Danger)
					}
					gui.Row(c).Gap(6).Children(func() {
						if components.Button(c, "重试", components.ButtonSecondary).Clicked() {
							s.retryPendingOp(op)
						}
						dismiss := "取消操作"
						if op.State == mailbox.OpConflict {
							dismiss = "忽略冲突"
						}
						if components.Button(c, dismiss, components.ButtonOutline).Clicked() {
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
