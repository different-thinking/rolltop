// File overview: What reading an attachment may cost.
//
// Attachment text is extracted while mail is being fetched, so the sender
// decides what is handed to the readers and nobody has to open the message
// first. Every reader therefore works inside three bounds: what a helper
// program is told about this process, how much it may hand back, and how long
// one message may keep the mailbox's sync turn busy.

package mailparse

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

const (
	// maxMessageExtractionTime bounds the readers of one message together. The
	// per-file limits alone let a message with hundreds of small attachments
	// hold a sync turn for the sum of them.
	maxMessageExtractionTime = 30 * time.Second
	// maxOfficeInflatedBytes bounds the unpacked parts of one office document
	// together. The size of the attachment says nothing about them: a zip of a
	// few kilobytes unpacks to gigabytes.
	maxOfficeInflatedBytes = 32 * 1024 * 1024
	officeExtractionTime   = 10 * time.Second
)

// runTextHelper runs a program that prints an attachment's text and returns at
// most limit bytes of it. A helper that prints more is stopped there, so the
// output is never held in full, and what it printed so far is kept: the index
// takes a bounded prefix of every document.
//
// The program parses a stranger's file, so it is started without this process's
// environment, which carries the master key and the database address.
func runTextHelper(ctx context.Context, limit int, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = textHelperEnv()
	out := &boundedOutput{limit: limit, full: cancel}
	cmd.Stdout = out
	// Without it a helper that left a child of its own holding the pipe would
	// keep Run waiting after the kill.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if out.overflowed {
		return out.data, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return out.data, nil
}

// boundedOutput keeps the first limit bytes written to it and calls full as
// soon as there are more.
type boundedOutput struct {
	limit      int
	full       func()
	data       []byte
	overflowed bool
}

func (o *boundedOutput) Write(p []byte) (int, error) {
	if room := o.limit - len(o.data); len(p) > room {
		o.data = append(o.data, p[:room]...)
		o.overflowed = true
		o.full()
		return room, errExtractionBudget
	}
	o.data = append(o.data, p...)
	return len(p), nil
}

// textHelperEnv is everything a helper is told: where programs are, where
// temporary files go, and a UTF-8 locale.
func textHelperEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "LC_ALL=C.UTF-8"}
}

var errExtractionBudget = errors.New("attachment extraction limit reached")

// boundedReader hands out bytes until a shared allowance or a deadline is used
// up, and then reports errExtractionBudget rather than an end of file, so a
// caller can tell "that was all of it" from "that was all it was allowed".
type boundedReader struct {
	r        io.Reader
	left     *int64
	deadline time.Time
}

func (b boundedReader) Read(p []byte) (int, error) {
	if *b.left <= 0 || time.Now().After(b.deadline) {
		return 0, errExtractionBudget
	}
	if int64(len(p)) > *b.left {
		p = p[:*b.left]
	}
	n, err := b.r.Read(p)
	*b.left -= int64(n)
	return n, err
}

// extractionBudget is the time the attachments of one message share.
type extractionBudget struct {
	mu   sync.Mutex
	left time.Duration
}

// spend runs one reader and charges what it took. Once the allowance is gone
// the remaining attachments are not read: the message is stored and shown as
// ever, and only their text is missing from search.
func (b *extractionBudget) spend(read func() string) string {
	if b == nil {
		return read()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left <= 0 {
		return ""
	}
	started := time.Now()
	text := read()
	b.left -= time.Since(started)
	return text
}
