package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/zhimoe/mote/internal/protocol"
	"github.com/zhimoe/mote/internal/security"
	"github.com/zhimoe/mote/internal/store"
	"github.com/zhimoe/mote/internal/workspace"
)

// ReviewChanges shows the latest journal entry for each path on the active branch.
func (r *Runtime) ReviewChanges(ctx context.Context, sid string) ([]protocol.FileSnapshot, error) {
	msgs, err := r.Store.ListBranch(ctx, sid, "")
	if err != nil {
		return nil, err
	}
	onBranch := map[string]bool{}
	for _, msg := range msgs {
		onBranch[msg.ID] = true
	}
	changes, err := r.SessionChanges(ctx, sid, "")
	if err != nil {
		return nil, err
	}
	var result []protocol.FileSnapshot
	seen := map[string]bool{}
	for _, sn := range slices.Backward(changes) {
		key := sn.Path
		if rel, err := workspace.Relative(r.Config.Workspace, sn.Path); err == nil {
			key = rel
		}
		if onBranch[sn.MessageID] && !seen[key] {
			result = append(result, sn)
			seen[key] = true
		}
	}
	return result, nil
}

// ReviewChange uses the same groups for preview and rejection. With no selection
// it restores the whole file, including the original mode and existence.
func (r *Runtime) ReviewChange(ctx context.Context, sid, id string, reject bool, hunks []int) (string, error) {
	changes, err := r.ReviewChanges(ctx, sid)
	if err != nil {
		return "", err
	}
	index := slices.IndexFunc(changes, func(sn protocol.FileSnapshot) bool { return sn.ID == id })
	if index < 0 {
		return "", errors.New("snapshot is not current; run /changes")
	}
	sn := changes[index]
	name, err := workspace.Relative(r.Config.Workspace, sn.Path)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(r.Config.Workspace)
	if err != nil {
		return "", err
	}
	defer root.Close()
	current, err := workspace.Read(root, name)
	if err != nil {
		return "", err
	}
	if current.Exists != sn.AfterExist || current.Exists && store.HashBytes(current.Data) != sn.AfterHash {
		return "", fmt.Errorf("conflict: %s changed after snapshot", name)
	}
	target := workspace.Image{Exists: sn.BeforeExist, Mode: 0600}
	if sn.BeforeExist {
		target.Data, err = r.Store.GetBlob(ctx, sn.BeforeHash)
		if err != nil {
			return "", err
		}
		if sn.BeforeMode != nil {
			target.Mode = os.FileMode(*sn.BeforeMode)
		} else if current.Exists {
			target.Mode = current.Mode
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s  %s  (%t → %t)\n", id, name, target.Exists, current.Exists)
	if !reject || len(hunks) > 0 {
		if !utf8.Valid(target.Data) || !utf8.Valid(current.Data) || len(target.Data)+len(current.Data) > 2<<20 {
			if len(hunks) > 0 {
				return "", errors.New("only whole-file rejection supported for binary or large changes")
			}
			return out.String() + "Binary or large change; inspect separately.", nil
		}
		split := func(data []byte) []string { return slices.Collect(strings.SplitAfterSeq(string(data), "\n")) }
		a, b := split(target.Data), split(current.Data)
		groups := difflib.NewMatcher(a, b).GetGroupedOpCodes(3)
		for _, h := range hunks {
			if h <= 0 || h > len(groups) {
				return "", errors.New("unknown hunk number")
			}
		}
		var selected strings.Builder
		cursor := 0
		for i, group := range groups {
			fmt.Fprintf(&out, "@@ hunk %d · line %d @@\n", i+1, group[0].J1+1)
			for _, op := range group {
				if op.Tag == 'e' {
					continue
				}
				for _, line := range a[op.I1:op.I2] {
					fmt.Fprintln(&out, "-"+strings.TrimSuffix(line, "\n"))
				}
				for _, line := range b[op.J1:op.J2] {
					fmt.Fprintln(&out, "+"+strings.TrimSuffix(line, "\n"))
				}
				if slices.Contains(hunks, i+1) {
					selected.WriteString(strings.Join(b[cursor:op.J1], ""))
					selected.WriteString(strings.Join(a[op.I1:op.I2], ""))
					cursor = op.J2
				}
			}
		}
		if len(hunks) > 0 {
			if !sn.BeforeExist || !sn.AfterExist {
				return "", errors.New("creation and deletion must be rejected as a whole")
			}
			selected.WriteString(strings.Join(b[cursor:], ""))
			target.Data = []byte(selected.String())
			target.Mode = current.Mode
		}
	}
	if !reject {
		return out.String(), nil
	}
	if decision, reason := r.Policy.Evaluate(sid, "apply_patch", protocol.RiskWrite, map[string]any{"path": name}); decision == security.DecisionDeny {
		return "", errors.New(reason)
	}
	err = r.engine.ApplyReviewed(ctx, sid, []workspace.Change{{Path: sn.Path, Before: current, After: target}})
	return "Restored " + name, err
}
