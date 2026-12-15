package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openai/openai-go/v3"
)

// saveAt saves a session with the given messages and sets its modification time.
func saveAt(t *testing.T, store SessionStore, id string, when time.Time, msgs ...openai.ChatCompletionMessageParamUnion) {
	t.Helper()
	a := New(openai.NewClient(), "m", "sys", nil)
	a.messages = append(a.messages, msgs...)
	if err := a.SaveSession(store.Path(id)); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(store.Path(id), when, when)
}

func TestSessionStore(t *testing.T) {
	store := SessionStore{Dir: filepath.Join(t.TempDir(), "sessions"), Keep: 2}
	if id, err := store.Latest(); err != nil || id != "" {
		t.Fatalf("empty store: id=%q err=%v", id, err)
	}

	now := time.Now()
	saveAt(t, store, "old", now.Add(-3*time.Hour), openai.UserMessage("fix the   login\nbug"), openai.AssistantMessage("done"))
	saveAt(t, store, "mid", now.Add(-2*time.Hour),
		openai.UserMessage(summaryPrefix+"earlier stuff"), openai.UserMessage("rename area"))
	saveAt(t, store, "new", now.Add(-1*time.Hour), openai.UserMessage("add tests"))

	list, err := store.List()
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].ID != "new" || list[1].ID != "mid" || list[2].ID != "old" {
		t.Errorf("order = %s, %s, %s; want newest first", list[0].ID, list[1].ID, list[2].ID)
	}
	// The title is the first real user message, whitespace collapsed; summaries are skipped.
	if list[2].Title != "fix the login bug" || list[2].Messages != 2 || list[1].Title != "rename area" {
		t.Errorf("titles = %q (%d msgs), %q", list[2].Title, list[2].Messages, list[1].Title)
	}
	if id, _ := store.Latest(); id != "new" {
		t.Errorf("latest = %q", id)
	}

	// Archives sit next to the sessions but are not sessions themselves.
	for _, id := range []string{"old", "mid"} {
		if err := AppendArchive(store.ArchivePath(id), ArchiveEntry{Kind: "elide", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("x")}}); err != nil {
			t.Fatal(err)
		}
	}
	if list, _ := store.List(); len(list) != 3 {
		t.Errorf("archives must not be listed as sessions: %d entries", len(list))
	}

	// Prune keeps the 2 most recent, and never the current session even if it is old.
	if err := store.Prune("old"); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"new": true, "mid": false, "old": true} {
		if _, err := os.Stat(store.Path(id)); (err == nil) != want {
			t.Errorf("after prune, %s exists = %v, want %v", id, err == nil, want)
		}
	}
	// A pruned session takes its archive with it; a kept one keeps it.
	if _, err := os.Stat(store.ArchivePath("mid")); err == nil {
		t.Error("archive of the pruned session is still there")
	}
	if _, err := os.Stat(store.ArchivePath("old")); err != nil {
		t.Error("archive of the kept session was removed")
	}
}

func TestNewIDUnique(t *testing.T) {
	store := SessionStore{Dir: t.TempDir()}
	first := store.NewID()
	os.WriteFile(store.Path(first), []byte("[]"), 0o600)
	if second := store.NewID(); second == first {
		t.Errorf("NewID reused %q", first)
	}
}

func TestMigrateLegacy(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "session.json")
	os.WriteFile(old, []byte(`[{"role":"user","content":"hello"}]`), 0o600)
	when := time.Date(2026, 12, 4, 9, 30, 15, 0, time.Local)
	os.Chtimes(old, when, when)

	store := SessionStore{Dir: filepath.Join(dir, "sessions")}
	id, err := store.MigrateLegacy(old)
	if err != nil || id != "2026-12-04_093015" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("the old file is still there")
	}
	if latest, _ := store.Latest(); latest != id {
		t.Errorf("latest = %q, want the migrated session", latest)
	}
	// Nothing to migrate the second time.
	if id, err := store.MigrateLegacy(old); id != "" || err != nil {
		t.Errorf("second migrate: id=%q err=%v", id, err)
	}
}
