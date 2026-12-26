package imapserver

import (
	"context"
	"fmt"

	"github.com/kiliant/go-imap"
	"github.com/kiliant/go-imap/internal/imapwire"
)

func handleExpunge(ctx context.Context, c *conn, command *queuedCommand) error {
	_, err := expungeSelected(ctx, c, command, false, nil, nil)
	return err
}

type uidExpungeArgs struct{ set string }

// parseUIDExpunge reads UID EXPUNGE's message set. RFC 4315 section 2.1 gives
// the command exactly one argument, and it is always a UID set — there is no
// sequence-numbered form, which is why this does not go through the usual
// commandUsesUIDs branch.
func parseUIDExpunge(decoder *imapwire.Decoder) (any, int64, error) {
	if !decoder.ExpectSP() {
		return nil, 0, decoder.Err()
	}
	args := &uidExpungeArgs{}
	if !expectMessageSet(decoder, &args.set) || !decoder.ExpectCRLF() {
		return nil, 0, decoder.Err()
	}
	return args, int64(len(args.set)), nil
}

// handleUIDExpunge implements UID EXPUNGE (RFC 4315 section 2.1): remove the
// messages that carry \Deleted *and* fall inside the given UID set, leaving
// every other deleted message in place.
//
// The point of the command is concurrency. A client that marks messages deleted
// and then sends a plain EXPUNGE also destroys anything another session flagged
// in the meantime; UID EXPUNGE removes exactly what this client asked for.
// Silently treating it as EXPUNGE would therefore lose other sessions' mail,
// which is why it is gated on the capability rather than approximated.
func handleUIDExpunge(ctx context.Context, c *conn, command *queuedCommand) error {
	args, _ := command.args.(*uidExpungeArgs)
	if args == nil {
		return c.writeBad(command.tag, "invalid UID EXPUNGE arguments")
	}
	if err := requireCapability(c, "UIDPLUS"); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	if c.state.selected == nil {
		return c.writeBad(command.tag, "no mailbox is selected")
	}
	// Always resolved as UIDs: the command has no sequence-numbered form.
	uids, ordered, err := resolveMessageSet(c.state.selected, args.set, true)
	if err != nil {
		return c.writeBad(command.tag, "invalid UID EXPUNGE message set")
	}
	// Only UID EXPUNGE is limited: RFC 9738 section 3.1 forbids it for EXPUNGE
	// and CLOSE.
	var limited *messageLimitHit
	if !c.state.selected.readOnly {
		if uids, limited, err = c.limitUIDExpunge(ctx, uids, ordered); err != nil {
			return writeBackendError(c, command.tag, command.name, err)
		}
	}
	_, err = expungeSelected(ctx, c, command, false, &uids, limited)
	return err
}

func handleClose(ctx context.Context, c *conn, command *queuedCommand) error {
	if c.state.selected != nil && c.state.selected.readOnly {
		return closeSelected(ctx, c, command)
	}
	completed, err := expungeSelected(ctx, c, command, true, nil, nil)
	if err != nil || !completed {
		return err
	}
	return closeSelected(ctx, c, command)
}

func closeSelected(ctx context.Context, c *conn, command *queuedCommand) error {
	selected := c.state.selected
	if selected == nil {
		return c.writeBad(command.tag, "no mailbox is selected")
	}
	releaseInstalledSelection(ctx, c, selected)
	return c.writeTagged(command.tag, "OK", "CLOSE completed")
}

// expungeSelected runs EXPUNGE over the whole mailbox, or over uids when
// UID EXPUNGE restricted it. A nil uids means "every deleted message", which is
// the contract the backend interface already carried before UID EXPUNGE
// existed. limited says that uids is only a part of what was asked for.
func expungeSelected(ctx context.Context, c *conn, command *queuedCommand, silent bool, uids *imap.UIDSet, limited *messageLimitHit) (bool, error) {
	selected := c.state.selected
	if selected == nil {
		return false, c.writeBad(command.tag, "no mailbox is selected")
	}
	if selected.readOnly {
		return false, writeTaggedCondition(c, command.tag, "NO", imap.CodeReadOnly, "", "mailbox is read-only")
	}
	// EXPUNGE may emit EXPUNGE (§7.4.1), so catch the selected snapshot up even
	// when a later pipelined command would otherwise keep an older removal
	// deferred. ADDs stuck behind that removal are invisible to selected.uids
	// until then; rejecting them from WriteExpunge was the SERVERBUG imaptest
	// stress hit once between-commands delivery stopped clearing the queue.
	if !silent {
		if err := c.drainUpdatesAllowingRemovals(updateAccounting{}); err != nil {
			return false, err
		}
	}
	origin := nextCommandOrigin()
	// The writer no longer converts UIDs to sequence numbers — drainUpdatesThrough
	// does, after every preceding revision is applied. Track duplicates only:
	// requiring membership in selected.uids races concurrent APPENDs whose ADD
	// batch lands in the queue after this snapshot is taken.
	seen := make(map[imap.UID]struct{})
	writer := newExpungeWriter(func(_ context.Context, uid imap.UID) error {
		if uid == 0 {
			return fmt.Errorf("imapserver: backend EXPUNGE returned UID 0")
		}
		if _, ok := seen[uid]; ok {
			return fmt.Errorf("imapserver: backend EXPUNGE returned duplicate UID %d", uid)
		}
		seen[uid] = struct{}{}
		return nil
	})
	err := selected.mailbox.Expunge(ctx, writer, uids, &ExpungeOptions{MutationOptions: MutationOptions{Origin: origin}})
	writer.core.close()
	if err != nil {
		return false, writeBackendError(c, command.tag, command.name, err)
	}
	if silent {
		// CLOSE discards this selection, including foreign queued removals.
		// RFC 3501 section 6.4.2 forbids EXPUNGE and VANISHED throughout it.
		return true, nil
	}
	clock := removalCheckpoint(ctx, c)
	// STATUS is captured before this drain, so changes reflected in its clock
	// are delivered (or retained behind the checkpoint fence) before the OK.
	if err := c.drainUpdatesAllowingRemovals(updateAccounting{origin: origin}); err != nil {
		return false, err
	}
	return true, writeRemovalCompletion(c, command, limited, clock)
}

// removalCheckpoint uses the existing selected-mailbox STATUS contract, so a
// QRESYNC backend needs no new interface or update field. Query before the
// final drain: every change included in this clock must reach the client or
// keep the explicit checkpoint behind it. A failure cannot undo a successful
// mutation; report it privately and retain the selection's safe checkpoint.
func removalCheckpoint(ctx context.Context, c *conn) uint64 {
	s := c.state.selected
	if s == nil || !c.state.enabled["QRESYNC"] || s.noModSeq {
		return 0
	}
	data, err := c.state.session.Status(ctx, s.name, &StatusOptions{Items: []imap.StatusItem{imap.StatusItemHighestModSeq}})
	if err == nil && data != nil {
		clock := data.HighestModSeq
		if value, ok := data.Number(imap.StatusItemHighestModSeq); ok {
			clock = value
		}
		if clock != 0 {
			return clock
		}
	}
	if err == nil {
		err = fmt.Errorf("imapserver: missing QRESYNC removal clock")
	}
	c.reportBackendError("STATUS HIGHESTMODSEQ", err)
	return max(uint64(1), s.snapshotModSeq)
}

func writeRemovalCompletion(c *conn, command *queuedCommand, limited *messageLimitHit, clock uint64) error {
	if clock == 0 {
		return writeLimitedCompletion(c, command, limited, "", "")
	}
	if c.hasUnreportedChanges() {
		clock = max(uint64(1), c.state.selected.snapshotModSeq)
	}
	return writeLimitedCompletion(c, command, limited, imap.CodeHighestModSeq, fmt.Sprint(clock))
}
