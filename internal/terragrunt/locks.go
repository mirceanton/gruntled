package terragrunt

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
)

// LeftLocks are the locks that an apply left behind when it was killed. It is private.
type LeftLocks struct {
	RunID string       `json:"run_id"`
	Locks []block.Lock `json:"locks"`
}

// askingID is the ID of no lock. OpenTofu refuses to remove a lock with another ID, and then says who holds it. It has no command that
// only asks.
const askingID = "gruntled-asks"

// lockQuestionLimit is how long the storage may take to say who holds a lock. Meanwhile, OpenTofu waits for approval.
const lockQuestionLimit = 30 * time.Second

var (
	lockIDField   = regexp.MustCompile(`(?m)^[^\w\n]*ID:[ \t]+(\S+)[ \t]*$`)
	lockOperation = regexp.MustCompile(`(?m)^[^\w\n]*Operation:[ \t]+(\S+)[ \t]*$`)
	lockCreated   = regexp.MustCompile(`(?m)^[^\w\n]*Created:[ \t]+(\S.*?)[ \t]*$`)
)

// heldLock returns the ID of the lock that text is about, or nothing if that can't be the one of an apply that has an identity, started at a
// time and had its lock at another.
func heldLock(text, identity string, started, had time.Time) string {
	var fields []string
	for _, field := range []*regexp.Regexp{lockIDField, lockOwner, lockOperation, lockCreated} {
		found := field.FindAllStringSubmatch(text, -1)
		if len(found) != 1 {
			return ""
		}
		fields = append(fields, found[0][1])
	}
	created, err := time.Parse("2006-01-02 15:04:05.999999999 -0700 MST", fields[3])
	if err != nil || created.Before(started) || !created.Before(had) || identity == "" || fields[1] != identity || fields[2] != "OperationTypeApply" {
		return ""
	}
	return fields[0]
}

// ownLock returns the ID of the lock that OpenTofu holds, or nothing if it can't tell. Call it only while OpenTofu, which has started at
// a time and planned already at another, waits for approval. It asks for that only while it has the lock, and nobody else can have it then
// unless they have removed that one by force. Whoever did that after OpenTofu began to plan has a newer lock. At any other time, the
// lock could be of someone else in the same container, who has the same identity.
func ownLock(ctx context.Context, tofu, identity string, started, planned time.Time) string {
	if !asksAboutLocks() {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, lockQuestionLimit)
	defer cancel()
	// It always fails.
	text, _ := unlock(ctx, tofu, askingID)
	return heldLock(string(text), identity, started, planned)
}

// clearLeftLocks removes the locks of a unit's state that an apply left behind. Any other lock stays, because it has another ID, and then
// the apply waits for it as usual. It runs in the directory that OpenTofu runs in.
func clearLeftLocks(ctx context.Context, tofu, unit string, left []LeftLocks, log io.Writer) {
	for _, run := range left {
		for _, lock := range run.Locks {
			if lock.Unit != unit || !asksAboutLocks() {
				continue
			}
			// It is usually gone if this fails, or someone else has one by now.
			if _, err := unlock(ctx, tofu, lock.ID); err == nil {
				fmt.Fprintf(log, "gruntled cleared the lock %s, which its run %s left when it was killed.\n", lock.ID, run.RunID)
			}
		}
	}
}

func unlock(ctx context.Context, tofu, id string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, tofu, "force-unlock", "-no-color", "-force", id)
	cmd.Env = standInEnvironment()
	return cmd.CombinedOutput()
}

// asksAboutLocks reports whether it is known what the backend of the unit in the current directory says to an ID that doesn't exist, and
// that it then changes nothing. Others were never tested.
func asksAboutLocks() bool {
	dir, err := os.Getwd()
	if err != nil {
		return false
	}
	backend, err := readBackend(dir)
	if err != nil || backend.Type != "s3" {
		return false
	}
	var config struct {
		Lockfile bool   `json:"use_lockfile"`
		Table    string `json:"dynamodb_table"`
	}
	return json.Unmarshal(backend.Config, &config) == nil && config.Lockfile && config.Table == ""
}
