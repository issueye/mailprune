package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/learningdog1/mailprune/internal/mail"
)

// Operator is the offline write-back side of an adapter: replay queued
// local operations against the server, in order, on one connection.
// A top-level error means the connection itself failed (nothing was
// decided; every op stays queued). Per-op outcomes distinguish
// applied, conflict (terminal: gone / validity changed / target
// missing) and transient failure.
type Operator interface {
	ApplyOps(ctx context.Context, settings mail.Settings, secret string,
		ops []mail.RemoteOp) ([]mail.OpOutcome, error)
}

// ApplyOps implements Operator.
func (g *Generic) ApplyOps(ctx context.Context, settings mail.Settings, secret string,
	ops []mail.RemoteOp) ([]mail.OpOutcome, error) {
	client, s, err := g.dialIMAP(ctx, settings, secret, nil)
	if err != nil {
		return nil, err
	}
	defer s.close()
	defer func() { _ = client.Close() }()
	defer func() { _ = client.Logout().Wait() }()

	outcomes := make([]mail.OpOutcome, len(ops))
	selected := ""
	var selectedValidity uint32
	stopped := false
	for i, op := range ops {
		if stopped {
			// Strict FIFO: a transiently failed op blocks the
			// queue behind it. Later ops are not attempted (and
			// must not be charged an attempt) until it lands.
			outcomes[i] = mail.OpOutcome{Status: mail.OpDeferred}
			continue
		}
		outcomes[i], selected, selectedValidity = g.applyOp(client, settings, op, selected, selectedValidity)
		if outcomes[i].Status == mail.OpFailed {
			stopped = true
		}
	}
	return outcomes, nil
}

// applyOp replays one operation, reusing the current selection when
// the source folder matches. It returns the outcome plus the folder
// now selected (a move's target check does not change selection).
func (g *Generic) applyOp(client *imapclient.Client, settings mail.Settings, op mail.RemoteOp,
	selected string, selectedValidity uint32) (mail.OpOutcome, string, uint32) {
	conflict := func(format string, args ...any) (mail.OpOutcome, string, uint32) {
		return mail.OpOutcome{Status: mail.OpConflict, Err: fmt.Sprintf(format, args...)},
			selected, selectedValidity
	}
	failed := func(err error) (mail.OpOutcome, string, uint32) {
		return mail.OpOutcome{Status: mail.OpFailed, Err: err.Error(),
			Connection: IsConnectionError(err)}, selected, selectedValidity
	}
	applied := mail.OpOutcome{Status: mail.OpApplied}

	if selected != op.Folder {
		sel, err := client.Select(op.Folder, nil).Wait()
		if err != nil {
			if IsConnectionError(err) {
				return failed(annotateSelectError(op.Folder, err))
			}
			return conflict("%v", annotateSelectError(op.Folder, err))
		}
		selected, selectedValidity = op.Folder, sel.UIDValidity
	}
	if op.UIDValidity != 0 && selectedValidity != 0 && op.UIDValidity != selectedValidity {
		return conflict("文件夹 %s 已重建（UIDValidity 变化），本地操作无法对应到服务器邮件", op.Folder)
	}

	uidSet := imap.UIDSet{}
	uidSet.AddNum(imap.UID(op.UID))

	// Existence first: STORE/MOVE on a vanished UID succeed silently
	// on many servers, which would swallow the conflict.
	found, err := client.Fetch(uidSet, &imap.FetchOptions{UID: true}).Collect()
	if err != nil {
		return failed(fmt.Errorf("IMAP 检查邮件存在失败: %w", err))
	}
	if len(found) == 0 {
		// A retry that finds the source gone may be looking at its
		// own previous success whose response was lost: a purge's
		// goal state is reached, and a move whose Message-ID is
		// already in the target has landed. Only a first attempt
		// (or a target without the message) is a plain conflict.
		if op.Kind == mail.OpPurge && op.Attempts > 0 {
			return applied, selected, selectedValidity
		}
		if isMoveKind(op.Kind) && op.MessageID != "" &&
			(op.CopyDone || op.Attempts > 0) {
			target, terr := moveTarget(client, settings, op)
			if terr != nil {
				return failed(terr)
			}
			if target != "" && target != op.Folder {
				present, serr := targetHasMessage(client, target, op.MessageID)
				// targetHasMessage leaves the target selected;
				// force a reselect of the source next time.
				selected, selectedValidity = "", 0
				if serr != nil {
					return failed(serr)
				}
				if present {
					return applied, selected, selectedValidity
				}
			}
		}
		return conflict("邮件已不在 %s（可能已被其他客户端移动或删除）", op.Folder)
	}

	switch op.Kind {
	case mail.OpMarkSeen, mail.OpMarkUnseen, mail.OpFlag, mail.OpUnflag:
		flag := imap.FlagSeen
		add := op.Kind == mail.OpMarkSeen || op.Kind == mail.OpFlag
		if op.Kind == mail.OpFlag || op.Kind == mail.OpUnflag {
			flag = imap.FlagFlagged
		}
		verb := imap.StoreFlagsAdd
		if !add {
			verb = imap.StoreFlagsDel
		}
		store := &imap.StoreFlags{Op: verb, Silent: true, Flags: []imap.Flag{flag}}
		if _, err := client.Store(uidSet, store, nil).Collect(); err != nil {
			return failed(fmt.Errorf("IMAP 更新标志失败: %w", err))
		}
		return applied, selected, selectedValidity

	case mail.OpPurge:
		// Without UIDPLUS the only expunge is the bare EXPUNGE,
		// which permanently removes every \Deleted message in the
		// folder — including ones other clients marked. Refuse
		// before marking anything; the mail stays put and the
		// conflict tells the user why.
		if !client.Caps().Has(imap.CapUIDPlus) {
			return conflict("服务器不支持 UIDPLUS，拒绝裸 EXPUNGE 以免误删其他已删除邮件；邮件保留在 %s", op.Folder)
		}
		if err := expungeUID(client, uidSet); err != nil {
			return failed(fmt.Errorf("IMAP EXPUNGE 失败: %w", err))
		}
		return applied, selected, selectedValidity

	default: // move / delete / archive
		target, err := moveTarget(client, settings, op)
		if err != nil {
			return failed(err)
		}
		if target == "" {
			return conflict("找不到目标文件夹（%s），服务器上可能没有对应特殊文件夹", op.TargetSpecial)
		}
		if target == op.Folder {
			return applied, selected, selectedValidity
		}
		exists, err := folderExists(client, target)
		if err != nil {
			return failed(err)
		}
		if !exists {
			return conflict("目标文件夹 %s 不存在", target)
		}
		// Idempotent move: if the target already holds this
		// Message-ID, an earlier attempt (or another client)
		// already copied it there — finish by removing the
		// source instead of COPYing a duplicate. This is what
		// makes COPY-then-fail retries safe.
		if op.MessageID != "" {
			present, serr := targetHasMessage(client, target, op.MessageID)
			selected, selectedValidity = "", 0
			if serr != nil {
				return failed(serr)
			}
			if present {
				if !client.Caps().Has(imap.CapUIDPlus) && !client.Caps().Has(imap.CapMove) {
					return conflict("目标文件夹 %s 已有该邮件，但服务器不支持 MOVE/UIDPLUS，无法安全移除源邮件；源邮件保留在 %s", target, op.Folder)
				}
				if _, err := client.Select(op.Folder, nil).Wait(); err != nil {
					if IsConnectionError(err) {
						return failed(annotateSelectError(op.Folder, err))
					}
					return conflict("%v", annotateSelectError(op.Folder, err))
				}
				selected = op.Folder
				if err := expungeUID(client, uidSet); err != nil {
					outcome, sel, validity := failed(fmt.Errorf("IMAP 移除源邮件失败: %w", err))
					outcome.Copied = true
					return outcome, sel, validity
				}
				return applied, selected, selectedValidity
			}
			// Not in the target: reselect the source and move.
			sel, err := client.Select(op.Folder, nil).Wait()
			if err != nil {
				if IsConnectionError(err) {
					return failed(annotateSelectError(op.Folder, err))
				}
				return conflict("%v", annotateSelectError(op.Folder, err))
			}
			selected, selectedValidity = op.Folder, sel.UIDValidity
		}
		copied, err := moveMessage(client, uidSet, target)
		if err != nil {
			if err == errNoSafeMove {
				return conflict("服务器不支持 MOVE/UIDPLUS，无法安全移动到 %s（裸 EXPUNGE 会误删其他已删除邮件）；邮件保留在 %s", target, op.Folder)
			}
			outcome, sel, validity := failed(fmt.Errorf("IMAP 移动到 %s 失败: %w", target, err))
			outcome.Copied = copied
			return outcome, sel, validity
		}
		return applied, selected, selectedValidity
	}
}

// resolveSpecial finds a special-use folder's server name via LIST
// (SPECIAL-USE requested, so localized names still map). Archive
// falls back to the all-mail view: on label-based servers there is
// no archive folder, and moving a message to all-mail is exactly
// what archiving means there. The all-mail view itself is excluded
// from sync, but it is a valid move target.
func resolveSpecial(client *imapclient.Client, providerKind string, special mail.SpecialUse) (string, error) {
	listed, err := listFolders(client)
	if err != nil {
		return "", err
	}
	allMail := ""
	for _, data := range listed {
		folder := classifyFolder(data, providerKind)
		if !folder.Selectable {
			continue
		}
		if folder.Special == special && !folder.Excluded {
			return folder.Name, nil
		}
		if folder.Special == mail.SpecialAll {
			allMail = folder.Name
		}
	}
	if special == mail.SpecialArchive {
		return allMail, nil
	}
	return "", nil
}

func folderExists(client *imapclient.Client, name string) (bool, error) {
	listed, err := client.List("", name, nil).Collect()
	if err != nil {
		return false, fmt.Errorf("IMAP 检查目标文件夹失败: %w", err)
	}
	for _, data := range listed {
		if data.Mailbox == name {
			return true, nil
		}
	}
	return false, nil
}

func isMoveKind(kind mail.OpKind) bool {
	return kind == mail.OpMove || kind == mail.OpDelete || kind == mail.OpArchive
}

// moveTarget resolves a move op's destination folder name.
func moveTarget(client *imapclient.Client, settings mail.Settings, op mail.RemoteOp) (string, error) {
	target := op.TargetFolder
	if target == "" && op.TargetSpecial != mail.SpecialNone {
		resolved, err := resolveSpecial(client, settings.ProviderKind, op.TargetSpecial)
		if err != nil {
			return "", err
		}
		target = resolved
	}
	return target, nil
}

// targetHasMessage reports whether folder already contains a
// message with this Message-ID (UID SEARCH on the header). It
// leaves folder selected read-only; callers reselect as needed.
func targetHasMessage(client *imapclient.Client, folder, messageID string) (bool, error) {
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return false, annotateSelectError(folder, err)
	}
	data, err := client.UIDSearch(&imap.SearchCriteria{
		Header: []imap.SearchCriteriaHeaderField{
			{Key: "Message-Id", Value: strings.Trim(messageID, "<>")},
		},
	}, nil).Wait()
	if err != nil {
		return false, fmt.Errorf("IMAP 检查目标文件夹已有邮件失败: %w", err)
	}
	return len(data.AllUIDs()) > 0, nil
}

// expungeUID marks one UID \Deleted and UID EXPUNGEs it. Callers
// check UIDPLUS first; this never falls back to a bare EXPUNGE.
func expungeUID(client *imapclient.Client, uidSet imap.UIDSet) error {
	store := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true,
		Flags: []imap.Flag{imap.FlagDeleted}}
	if _, err := client.Store(uidSet, store, nil).Collect(); err != nil {
		return err
	}
	return client.UIDExpunge(uidSet).Close()
}

// errNoSafeMove means the server offers neither MOVE nor UIDPLUS, so
// a move could only finish with a bare EXPUNGE.
var errNoSafeMove = fmt.Errorf("provider: no safe move (MOVE/UIDPLUS unsupported)")

// moveMessage moves one UID, sequentially. The library's Move fallback
// pipelines COPY + STORE + EXPUNGE before the COPY result is known, so
// a failed COPY would still delete the source; here each step waits
// for the previous one, and the source is only marked \Deleted after
// the COPY is confirmed. Without UIDPLUS the fallback is refused
// outright rather than finishing with a bare EXPUNGE.
// moveMessage returns copied=true when the COPY into the target was
// confirmed but removing the source then failed, so the caller can
// persist that fact and the retry will not duplicate the copy.
func moveMessage(client *imapclient.Client, uidSet imap.UIDSet, target string) (bool, error) {
	if client.Caps().Has(imap.CapMove) {
		_, err := client.Move(uidSet, target).Wait()
		return false, err
	}
	if !client.Caps().Has(imap.CapUIDPlus) {
		return false, errNoSafeMove
	}
	if _, err := client.Copy(uidSet, target).Wait(); err != nil {
		return false, err // source untouched: nothing was marked or expunged
	}
	if err := expungeUID(client, uidSet); err != nil {
		return true, err
	}
	return true, nil
}
