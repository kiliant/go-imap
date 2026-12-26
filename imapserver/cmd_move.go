package imapserver

import (
	"context"

	"github.com/kiliant/go-imap"
)

func handleMove(ctx context.Context, c *conn, command *queuedCommand) error {
	args, _ := command.args.(*copyArgs)
	if args == nil {
		return c.writeBad(command.tag, "invalid MOVE arguments")
	}
	if err := requireUIDCommand(c, command); err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	if c.state.selected.readOnly {
		return writeTaggedCondition(c, command.tag, "NO", imap.CodeReadOnly, "", "mailbox is read-only")
	}
	mover, ok := c.state.selected.mailbox.(MoveMailbox)
	if !ok || !supportsAtomicMove(ctx, &c.state, c.server.backend) {
		return writeTaggedCondition(c, command.tag, "NO", imap.CodeCannot, "", "atomic MOVE is unavailable")
	}
	if err := requireCapability(c, "MOVE"); err != nil {
		return c.writeBad(command.tag, err.Error())
	}
	origin := nextCommandOrigin()
	// MOVE may emit EXPUNGE (§7.4.1 / RFC 6851). Catch the selected snapshot up
	// before resolving the set and asking the backend, for the same reason
	// EXPUNGE does: a deferred older removal parks every ADD behind it.
	if err := c.drainUpdatesAllowingRemovals(updateAccounting{}); err != nil {
		return err
	}
	uids, ordered, err := resolveMessageSet(c.state.selected, args.set, commandUsesUIDs(command))
	if err != nil {
		return c.writeBad(command.tag, "invalid MOVE message set")
	}
	// RFC 9738 section 3.1 lets a limited MOVE process a part of its messages.
	// The backend still moves that part atomically.
	ordered, limited := c.limitMessages(ctx, ordered)
	if limited != nil {
		uids = imap.UIDSetNum(ordered...)
	}
	data, err := mover.Move(ctx, uids, args.destination, &MoveOptions{MutationOptions: MutationOptions{Origin: origin}})
	if err != nil {
		return writeBackendError(c, command.tag, command.name, err)
	}
	if codeArgs, ok := copyUIDArgs(data); ok {
		writeUntaggedOK(c, imap.CodeCopyUID, codeArgs, "messages moved")
	}
	// The backend's source-removal batch is the canonical ordering. Writing the
	// returned UIDs first can race an older queued removal and map them through a
	// stale sequence view, just like EXPUNGE.
	clock := removalCheckpoint(ctx, c)
	if err := c.drainUpdatesAllowingRemovals(updateAccounting{origin: origin}); err != nil {
		return err
	}
	return writeRemovalCompletion(c, command, limited, clock)
}
