// Package state keeps what a pass learned about Plex for the next pass: the
// machine identifier of the server it pinned and how many items each movie and
// show library listed. A missing file is a cold start.
package state

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"

	"github.com/cplieger/go/filesafe"
)

// maxStateBytes bounds the read and the write. A machine identifier and one
// short entry per library fit in a few KiB, so the cap only stops a foreign or
// corrupt file from being read whole.
const maxStateBytes = 1 << 20

// State is the content of the state file.
type State struct {
	Libraries         map[string]Library `json:"libraries"`
	MachineIdentifier string             `json:"machine_identifier"`
}

// Library is what the last guarded pass recorded for one Plex section, keyed
// by section key in State.Libraries. Title only names a section that is gone.
type Library struct {
	Title string `json:"title"`
	Items int    `json:"items"`
}

// Shrink is one library Shrunk reports. Listed is false for a library
// missing from the current read; Last is 0 for one with no recorded count.
type Shrink struct {
	Key    string
	Title  string
	Last   int
	Now    int
	Listed bool
}

// Load reads the state file at path, an absolute clean path. A missing file
// returns the zero State and nil. A file that cannot be read, holds anything
// but one State object, or names no machine identifier is an error.
func Load(ctx context.Context, path string) (State, error) {
	data, err := filesafe.ReadBounded(ctx, path, maxStateBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("state: read %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s State
	if err := dec.Decode(&s); err != nil {
		return State{}, fmt.Errorf("state: decode %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return State{}, fmt.Errorf("state: decode %s: data after the state object", path)
	}
	if s.MachineIdentifier == "" {
		return State{}, fmt.Errorf("state: %s names no machine_identifier", path)
	}
	return s, nil
}

// Save replaces the state file at path atomically: a crash leaves the old
// file or the new one, never a mix.
func Save(ctx context.Context, path string, s State) error {
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("state: encode: %w", err)
	}
	if _, err := filesafe.WriteFile(ctx, path, data, filesafe.WithMaxBytes(maxStateBytes)); err != nil {
		return fmt.Errorf("state: write %s: %w", path, err)
	}
	return nil
}

// Shrunk reports, sorted by key, each library in now that lists no items or
// fewer than half the items last recorded for it, and each library in last
// that is missing from now, which lists none. A library only in now that lists
// items is not judged. The docs state this rule; a change here changes them.
func Shrunk(last, now map[string]Library) []Shrink {
	var out []Shrink
	for key, cur := range now {
		was := last[key]
		if cur.Items == 0 || cur.Items*2 < was.Items {
			out = append(out, Shrink{Key: key, Title: cur.Title, Last: was.Items, Now: cur.Items, Listed: true})
		}
	}
	for key, was := range last {
		if _, listed := now[key]; !listed && was.Items > 0 {
			out = append(out, Shrink{Key: key, Title: was.Title, Last: was.Items})
		}
	}
	slices.SortFunc(out, func(a, b Shrink) int { return cmp.Compare(a.Key, b.Key) })
	return out
}
