package state

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSaveThenLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	want := State{
		MachineIdentifier: "abc123",
		Libraries: map[string]Library{
			"1": {Title: "Movies", Items: 1234},
			"2": {Title: "TV Shows", Items: 310},
		},
	}
	if err := Save(t.Context(), path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(t.Context(), path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.MachineIdentifier != want.MachineIdentifier {
		t.Errorf("MachineIdentifier = %q, want %q", got.MachineIdentifier, want.MachineIdentifier)
	}
	if len(got.Libraries) != len(want.Libraries) {
		t.Errorf("Libraries = %v, want %v", got.Libraries, want.Libraries)
	}
	for key, lib := range want.Libraries {
		if got.Libraries[key] != lib {
			t.Errorf("Libraries[%q] = %+v, want %+v", key, got.Libraries[key], lib)
		}
	}
}

func TestLoad_MissingFileIsAColdStart(t *testing.T) {
	dir := t.TempDir()
	for name, path := range map[string]string{
		"no file":      filepath.Join(dir, "state.json"),
		"no directory": filepath.Join(dir, "missing", "state.json"),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Load(t.Context(), path)
			if err != nil {
				t.Fatalf("Load: %v, want nil", err)
			}
			if got.MachineIdentifier != "" || got.Libraries != nil {
				t.Errorf("Load = %+v, want the zero State", got)
			}
		})
	}
}

func TestLoad_RefusesABadFile(t *testing.T) {
	cases := map[string][]byte{
		"corrupt JSON":                   []byte(`{"machine_identifier":`),
		"unknown field":                  []byte(`{"machine_identifier":"abc","libraries":{},"version":2}`),
		"empty machine_identifier":       []byte(`{"machine_identifier":"","libraries":{"1":{"title":"Movies","items":3}}}`),
		"no machine_identifier":          []byte(`{"libraries":{}}`),
		"JSON null":                      []byte(`null`),
		"data after the state object":    []byte(`{"machine_identifier":"abc","libraries":{}} {}`),
		"over the 1 MiB cap":             append([]byte(`{"machine_identifier":"abc","libraries":{}}`), bytes.Repeat([]byte(" "), 1<<20)...),
		"unknown field inside a library": []byte(`{"machine_identifier":"abc","libraries":{"1":{"title":"Movies","items":3,"agent":"x"}}}`),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(t.Context(), path); err == nil {
				t.Errorf("Load(%s) = nil error, want an error", name)
			}
		})
	}
}

func TestShrunk(t *testing.T) {
	cases := []struct {
		name      string
		last, now int
		want      bool
	}{
		{"10 to 5 passes", 10, 5, false},
		{"10 to 4 stops", 10, 4, true},
		{"1 to 0 stops", 1, 0, true},
		{"2 to 1 passes", 2, 1, false},
		{"3 to 1 stops", 3, 1, true},
		{"0 to 0 stops", 0, 0, true},
		{"growth passes", 4, 9, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Shrunk(
				map[string]Library{"1": {Title: "Movies", Items: tc.last}},
				map[string]Library{"1": {Title: "Films", Items: tc.now}},
			)
			if !tc.want {
				if len(got) != 0 {
					t.Errorf("Shrunk = %+v, want nothing reported", got)
				}
				return
			}
			want := []Shrink{{Key: "1", Title: "Films", Last: tc.last, Now: tc.now, Listed: true}}
			if !slices.Equal(got, want) {
				t.Errorf("Shrunk = %+v, want %+v", got, want)
			}
		})
	}

	t.Run("a library gone from now counts as empty", func(t *testing.T) {
		got := Shrunk(
			map[string]Library{"1": {Title: "Movies", Items: 5}, "2": {Title: "TV Shows", Items: 3}},
			map[string]Library{"2": {Title: "TV Shows", Items: 3}},
		)
		want := []Shrink{{Key: "1", Title: "Movies", Last: 5, Now: 0}}
		if !slices.Equal(got, want) {
			t.Errorf("Shrunk = %+v, want %+v", got, want)
		}
	})

	t.Run("a library new in now that lists items is not judged", func(t *testing.T) {
		got := Shrunk(
			map[string]Library{"1": {Title: "Movies", Items: 5}},
			map[string]Library{"1": {Title: "Movies", Items: 5}, "9": {Title: "Anime", Items: 1}},
		)
		if len(got) != 0 {
			t.Errorf("Shrunk = %+v, want nothing reported", got)
		}
	})

	t.Run("a library new in now that lists none stops", func(t *testing.T) {
		got := Shrunk(nil, map[string]Library{"1": {Title: "Movies", Items: 3}, "9": {Title: "Anime", Items: 0}})
		want := []Shrink{{Key: "9", Title: "Anime", Last: 0, Now: 0, Listed: true}}
		if !slices.Equal(got, want) {
			t.Errorf("Shrunk = %+v, want %+v", got, want)
		}
	})

	t.Run("several shrinks come sorted by key", func(t *testing.T) {
		got := Shrunk(
			map[string]Library{"3": {Title: "C", Items: 9}, "1": {Title: "A", Items: 9}, "2": {Title: "B", Items: 9}},
			map[string]Library{"2": {Title: "B", Items: 9}, "4": {Title: "D", Items: 0}},
		)
		want := []Shrink{{Key: "1", Title: "A", Last: 9}, {Key: "3", Title: "C", Last: 9}, {Key: "4", Title: "D", Listed: true}}
		if !slices.Equal(got, want) {
			t.Errorf("Shrunk = %+v, want %+v", got, want)
		}
	})
}
