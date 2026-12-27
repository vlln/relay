package app

import (
	"context"
	"fmt"
	"strings"

	"relay/ext/session"
	"relay/ext/store"
)

func handleSessionSlash(sess *acpSession, line string) (bool, string, error) {
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/tree":
		return true, session.FormatTree(sess.dir, session.TreeOptions{}), nil
	case "/compact":
		kept, err := session.CompactManualWithProfile(context.Background(), sess.rpc, sess.dir, sess.profileDir, 2, arg)
		if err != nil {
			return true, "", err
		}
		return true, fmt.Sprintf("[compact] first_kept_id=%s\n", kept), nil
	case "/checkout":
		if arg == "" {
			return true, "[checkout] usage: /checkout <id|root>\n", nil
		}
		var target *string
		if arg != "root" {
			resolved, err := session.ResolveEntryID(sess.dir, arg)
			if err != nil {
				return true, "", err
			}
			target = &resolved
		}
		if err := sess.rpc.Checkout(target); err != nil {
			return true, "", err
		}
		branch, leaf := "main", "root"
		if l, err := store.Open(sess.dir); err == nil {
			branch = l.ActiveBranch()
			if lid := l.ActiveLeafID(); lid != "" {
				leaf = lid
			}
			_ = l.Close()
		}
		return true, fmt.Sprintf("[checkout] branch=%s leaf=%s\n", branch, leaf), nil
	default:
		return false, "", nil
	}
}
