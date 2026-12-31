package dev

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
)

func TestNewDirectoryWatch(t *testing.T) {
	root := t.TempDir()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, name := range []string{"vendor", ".git", "node_modules", "pkg"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0755); err != nil {
			t.Fatal(err)
		}
		changed, err := trackChange(w, fsnotify.Event{Op: fsnotify.Create, Name: dir})
		if err != nil || changed != (name == "pkg") {
			t.Fatal(name, changed, err)
		}
	}
	if got := len(w.WatchList()); got != 2 {
		t.Fatalf("watch list: %v", w.WatchList())
	}
	for _, name := range []string{"file.go", "file.go.tmp"} {
		changed, err := trackChange(w, fsnotify.Event{Op: fsnotify.Write, Name: name})
		if err != nil || changed != (name == "file.go") {
			t.Fatal(name, changed, err)
		}
	}
}
