package terragrunt

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"time"
)

// LeftLocks says which locks an apply that was killed can have left behind. It is private.
type LeftLocks struct {
	RunID string `json:"run_id"`
	// Identity is what LockIdentity returned for the run.
	Identity string `json:"lock_identity"`
	// From is when the run started, and Until when it was certainly gone.
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
	// Units holds the paths of the units whose apply had started.
	Units []string `json:"units"`
}

// askingID is the ID of no lock. OpenTofu refuses to remove a lock with another ID, and then says who holds it. It has no command that
// only asks.
const askingID = "gruntled-asks"

var (
	lockID        = regexp.MustCompile(`(?m)^[^\w\n]*ID:[ \t]+([0-9A-Za-z][0-9A-Za-z-]*)[ \t]*$`)
	lockOperation = regexp.MustCompile(`(?m)^[^\w\n]*Operation:[ \t]+(\S+)[ \t]*$`)
	lockCreated   = regexp.MustCompile(`(?m)^[^\w\n]*Created:[ \t]+(\S.*?)[ \t]*$`)
)

// leftLock returns the ID of the lock that text is about, and the run that left it. The ID is empty unless it is certain that one of
// these runs did.
func leftLock(text, unit string, left []LeftLocks) (id, runID string) {
	var fields []string
	for _, field := range []*regexp.Regexp{lockID, lockOwner, lockOperation, lockCreated} {
		found := field.FindAllStringSubmatch(text, -1)
		if len(found) != 1 {
			return "", ""
		}
		fields = append(fields, found[0][1])
	}
	created, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", fields[3])
	if err != nil || fields[2] != "OperationTypeApply" {
		return "", ""
	}
	for _, run := range left {
		if run.Identity != "" && run.Identity == fields[1] && slices.Contains(run.Units, unit) && !created.Before(run.From) && created.Before(run.Until) {
			return fields[0], run.RunID
		}
	}
	return "", ""
}

// clearLeftLock removes the lock of a unit's state if an apply that was killed left it there. Any other lock stays, and then the apply
// waits for it as usual. It runs in the directory that OpenTofu runs in.
func clearLeftLock(ctx context.Context, tofu, unit string, left []LeftLocks, log io.Writer) {
	if !slices.ContainsFunc(left, func(run LeftLocks) bool { return slices.Contains(run.Units, unit) }) {
		return
	}
	dir, err := os.Getwd()
	if err != nil {
		return
	}
	// What other backends say to an ID that doesn't exist was never tested.
	if backend, err := readBackend(dir); err != nil || backend.Type != "s3" || !locksState(dir) {
		return
	}
	unlock := func(id string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, tofu, "force-unlock", "-no-color", "-force", id)
		cmd.Env = standInEnvironment()
		return cmd.CombinedOutput()
	}
	// It always fails.
	text, _ := unlock(askingID)
	id, runID := leftLock(string(text), unit, left)
	if id == "" {
		return
	}
	if text, err := unlock(id); err != nil {
		fmt.Fprintf(log, "gruntled can't clear the lock %s that its run %s left: %v\n%s\n", id, runID, err, text)
		return
	}
	fmt.Fprintf(log, "gruntled cleared the lock %s, which its run %s left when it was killed.\n", id, runID)
}
