package state

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"webllm-local-agent/internal/protocol"
)

func archiveFixture(t *testing.T, n int) (*DirectChatManager, protocol.DirectSession, []protocol.DirectMessage) {
	t.Helper()
	t.Setenv("WLA_HOME", "")
	m := NewDirectChatManager(t.TempDir())
	t.Cleanup(func() { _ = m.Close() })
	if m.sqlStore == nil {
		t.Fatal("no SQLite store")
	}
	sess := protocol.DirectSession{Room: "room", Actor: "actor", Key: DirectKey("room", "actor"), Backend: protocol.BackendWebLLM, MessageCount: n}
	msgs := make([]protocol.DirectMessage, n)
	for i := range msgs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = protocol.DirectMessage{ID: fmt.Sprintf("id-%d", i), Seq: i + 1, Role: role, Content: fmt.Sprintf("text-%d", i)}
	}
	if err := m.sqlStore.ReplaceThreadAndMessages(sess, msgs); err != nil {
		t.Fatal(err)
	}
	m.loadAll()
	return m, sess, msgs
}

func requireArchiveError(t *testing.T, err error, code string) {
	t.Helper()
	if de, ok := protocol.AsDomainError(err); !ok || de.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestDirectArchiveIncompleteHistory(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"missing", `DELETE FROM direct_messages WHERE seq = 1`},
		{"corrupt", `UPDATE direct_messages SET payload_json = '{' WHERE seq = 1`},
		{"null", `UPDATE direct_messages SET payload_json = 'null' WHERE seq = 1`},
		{"query", `ALTER TABLE direct_messages RENAME TO unavailable`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, sess, msgs := archiveFixture(t, maxDirectMessages+2)
			m.wgDB.ImportFromDirectMessages(sess, msgs)
			if _, err := m.sqlStore.db.Exec(tc.sql); err != nil {
				t.Fatal(err)
			}
			for _, save := range []func(string, string, string, string) (*protocol.DirectArchiveEntry, error){m.ArchiveSnapshot, m.Archive} {
				entry, err := save(sess.Room, sess.Actor, "test", "")
				requireArchiveError(t, err, "ARCHIVE_READ_FAILED")
				if entry != nil || m.ListArchives().Total != 0 {
					t.Fatal("incomplete archive published")
				}
				if th := m.threads[sess.Key]; th == nil || th.totalMessages != len(msgs) || len(th.messages) != maxDirectMessages {
					t.Fatal("active thread changed")
				}
				if rec, ok := m.wgDB.Get(sess.Key); !ok || len(rec.Messages) != len(msgs) {
					t.Fatal("WebLLM history changed")
				}
				var rows int
				if err := m.sqlStore.db.QueryRow(`SELECT count(*) FROM direct_threads WHERE session_key = ?`, sess.Key).Scan(&rows); err != nil || rows != 1 {
					t.Fatalf("source thread lost: %d, %v", rows, err)
				}
			}
		})
	}
}

func TestLocalCompactRequiresSnapshot(t *testing.T) {
	m, sess, msgs := archiveFixture(t, 12)
	if _, err := m.sqlStore.db.Exec(`CREATE TRIGGER reject_snapshot BEFORE INSERT ON direct_archives BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	_, count, err := m.Compact(sess.Room, sess.Actor, 6)
	requireArchiveError(t, err, "ARCHIVE_WRITE_FAILED")
	if _, got := m.History(sess.Room, sess.Actor); count != 0 || !reflect.DeepEqual(msgs, got) {
		t.Fatal("failed snapshot changed history")
	}
	if _, err := m.sqlStore.db.Exec(`DROP TRIGGER reject_snapshot`); err != nil {
		t.Fatal(err)
	}
	if _, n, err := m.Compact(sess.Room, sess.Actor, 6); err != nil || n != 6 || m.ListArchives().Total != 1 {
		t.Fatal(n, err)
	}
}

func TestDirectArchiveLongRoundTrip(t *testing.T) {
	m, sess, msgs := archiveFixture(t, maxDirectMessages+2)
	if _, _, _, err := m.BeginTurn(sess.Room, sess.Actor, "in flight", nil, nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err := m.ArchiveSnapshot(sess.Room, sess.Actor, "snapshot", "")
	if err != nil || snapshot == nil || snapshot.MessageCount != len(msgs) {
		t.Fatalf("snapshot: %v, %v", snapshot, err)
	}
	if _, _, got, err := m.ReadArchive(snapshot.ID); err != nil || !reflect.DeepEqual(msgs, got) {
		t.Fatalf("snapshot history: %d, %v", len(got), err)
	}
	_, expected := m.History(sess.Room, sess.Actor)
	entry, err := m.Archive(sess.Room, sess.Actor, "full", "")
	if err != nil || entry == nil || entry.MessageCount != len(msgs)+1 {
		t.Fatalf("archive: %v, %v", entry, err)
	}
	prev := m.Configure(sess.Room, sess.Actor, sess.Backend, "empty", "", "", "")
	s, got, err := m.RestoreArchive(entry.ID)
	if err != nil || !reflect.DeepEqual(expected, got) || s.Rev <= prev.Rev || s.LocalDB == nil || s.LocalDB.MessageCount != len(got) {
		t.Fatalf("restore: %d, %v, %v", len(got), s, err)
	}
	if len(m.threads[sess.Key].messages) != maxDirectMessages {
		t.Fatal("restored hot window has wrong size")
	}
	if _, _, err := m.RestoreArchive(entry.ID); err == nil {
		t.Fatal("second restore succeeded")
	}
	dir := m.sqlStore.dataDir
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reloaded := NewDirectChatManager(dir)
	defer reloaded.Close()
	s, got = reloaded.History(sess.Room, sess.Actor)
	if !reflect.DeepEqual(expected, got) || s.LocalDB == nil || s.LocalDB.MessageCount != len(expected) {
		t.Fatal("incomplete history after restart")
	}
}

func TestDirectArchiveMissingRowsAfterRestart(t *testing.T) {
	for _, remain := range []int{0, maxDirectMessages, maxDirectMessages + 1} {
		t.Run(fmt.Sprint(remain), func(t *testing.T) {
			m, sess, _ := archiveFixture(t, maxDirectMessages+2)
			if _, err := m.sqlStore.db.Exec(`DELETE FROM direct_messages WHERE seq > ?`, remain); err != nil {
				t.Fatal(err)
			}
			dir := m.sqlStore.dataDir
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			reloaded := NewDirectChatManager(dir)
			defer reloaded.Close()
			_, err := reloaded.ArchiveSnapshot(sess.Room, sess.Actor, "p", "")
			requireArchiveError(t, err, "ARCHIVE_READ_FAILED")
			_, err = reloaded.Archive(sess.Room, sess.Actor, "p", "")
			requireArchiveError(t, err, "ARCHIVE_READ_FAILED")
			if _, ok := reloaded.PeekSession(sess.Room, sess.Actor); !ok || reloaded.ListArchives().Total != 0 {
				t.Fatal("incomplete source archived after restart")
			}
		})
	}
}

func TestDirectArchiveRestoreRenamedSnapshot(t *testing.T) {
	m, sess, msgs := archiveFixture(t, 2)
	entry, err := m.ArchiveSnapshot(sess.Room, sess.Actor, "p", "")
	if err != nil || entry == nil {
		t.Fatal(err)
	}
	renamed, err := m.Rename(sess.Room, sess.Actor, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "ARCHIVE_RESTORE_CONFLICT")
	if got, err := m.sqlStore.LoadThreadMessages(renamed.Key); err != nil || !reflect.DeepEqual(got, msgs) {
		t.Fatal("snapshot stole messages from a renamed session")
	}
	if _, ok := m.PeekSession(sess.Room, sess.Actor); ok {
		t.Fatal("failed restore created an active thread")
	}
}

func TestDirectArchiveRestoreConflict(t *testing.T) {
	m, sess, msgs := archiveFixture(t, 2)
	entry, err := m.Archive(sess.Room, sess.Actor, "p", "")
	if err != nil || entry == nil {
		t.Fatal(err)
	}
	_, _, gen, err := m.BeginTurn(sess.Room, sess.Actor, "new question", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "TURN_IN_PROGRESS")
	m.FinishTurn(sess.Room, sess.Actor, gen, "new answer", nil, "", false, nil, false, "", 0, false, "")
	_, active := m.History(sess.Room, sess.Actor)
	m.wgDB.ImportFromDirectMessages(sess, active)
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "ARCHIVE_RESTORE_CONFLICT")
	if _, got := m.History(sess.Room, sess.Actor); !reflect.DeepEqual(got, active) {
		t.Fatal("active memory overwritten")
	}
	if got, err := m.sqlStore.LoadThreadMessages(sess.Key); err != nil || !reflect.DeepEqual(got, active) {
		t.Fatal("active SQLite history overwritten")
	}
	if rec, ok := m.wgDB.Get(sess.Key); !ok || len(rec.Messages) != 2 || rec.Messages[0].Content != "new question" {
		t.Fatal("active WebLLM history overwritten")
	}
	if _, _, got, err := m.ReadArchive(entry.ID); err != nil || !reflect.DeepEqual(got, msgs) {
		t.Fatal("archive changed")
	}
	delete(m.threads, sess.Key)
	m.wgDB.Reset(sess.Key)
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "ARCHIVE_RESTORE_CONFLICT")
}

func TestDirectArchiveRestoreRollback(t *testing.T) {
	for _, table := range []string{"direct_threads", "direct_messages", "webllm_sessions"} {
		t.Run(table, func(t *testing.T) {
			m, sess, _ := archiveFixture(t, 2)
			entry, err := m.Archive(sess.Room, sess.Actor, "p", "")
			if err != nil || entry == nil {
				t.Fatal(err)
			}
			m.Configure(sess.Room, sess.Actor, sess.Backend, "keep", "", "", "")
			prev := m.threads[sess.Key]
			before := m.wgDB.EnsureSession(sess.Key, sess.Room, sess.Actor, "", "keep")
			if _, err := m.sqlStore.db.Exec(`CREATE TRIGGER reject_restore BEFORE INSERT ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'write blocked'); END`); err != nil {
				t.Fatal(err)
			}
			_, got, err := m.RestoreArchive(entry.ID)
			requireArchiveError(t, err, "ARCHIVE_RESTORE_FAILED")
			if len(got) != 0 || m.threads[sess.Key] != prev || prev.session.Title != "keep" || m.PersistHealth().WriteErrorCount != 1 {
				t.Fatal("failed restore published or ignored")
			}
			if after, ok := m.wgDB.Get(sess.Key); !ok || !reflect.DeepEqual(before, after) {
				t.Fatal("WebLLM cache changed")
			}
			m.loadAll()
			if s, msgs := m.History(sess.Room, sess.Actor); s.Title != "keep" || len(msgs) != 0 || m.ListArchives().Total != 1 {
				t.Fatal("SQLite changes were not rolled back")
			}
			if after, ok := NewWebLLMDBWithSQLite(m.sqlStore.dataDir, m.sqlStore).Get(sess.Key); !ok || !reflect.DeepEqual(before, after) {
				t.Fatal("WebLLM SQLite history changed")
			}
		})
	}
}

func TestDirectArchiveRestoreWebLLMOnlyHistory(t *testing.T) {
	m, sess, msgs := archiveFixture(t, 2)
	entry, err := m.Archive(sess.Room, sess.Actor, "p", "")
	if err != nil || entry == nil {
		t.Fatal(err)
	}
	msgs[0].Content = "active WebLLM history"
	m.wgDB.ImportFromDirectMessages(sess, msgs)
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "ARCHIVE_RESTORE_CONFLICT")
	delete(m.wgDB.records, sess.Key)
	_, _, err = m.RestoreArchive(entry.ID)
	requireArchiveError(t, err, "ARCHIVE_RESTORE_CONFLICT")
	rec, ok := NewWebLLMDBWithSQLite(m.sqlStore.dataDir, m.sqlStore).Get(sess.Key)
	if !ok || len(rec.Messages) != 2 || rec.Messages[0].Content != msgs[0].Content {
		t.Fatal("WebLLM history overwritten")
	}
}

func TestDirectArchiveIDRoundTrip(t *testing.T) {
	for _, prefix := range []string{"", "a", "ab"} {
		name := prefix + strings.Repeat("\u754c", 16)
		want := prefix + strings.Repeat("\u754c", (40-len(prefix))/3)
		if got := safeFilePart(name); got != want || !utf8.ValidString(got) || slugProjectID(name) != want {
			t.Fatalf("invalid project slug %q", got)
		}
	}
	for _, bad := range []string{"", "../x", "x/..", "x/.", "./x", "x/...", "/x", "x/", "x//y", "a/b/c", `a\..\b`, `C:\x`, "x/y:z", "x/y\x00"} {
		_, err := validateArchiveID(bad)
		requireArchiveError(t, err, "INVALID_ARCHIVE_ID")
	}
	m, sess, msgs := archiveFixture(t, 2)
	name := "a..b" + strings.Repeat("\u754c", 16)
	actor := "dev.." + strings.Repeat("\u754c", 16)
	if _, err := m.Rename(sess.Room, sess.Actor, actor); err != nil {
		t.Fatal(err)
	}
	entry, err := m.Archive(sess.Room, actor, name, "")
	if err != nil || entry == nil || !utf8.ValidString(entry.ID) || !strings.Contains(entry.ID, "..") {
		t.Fatalf("archive: %v, %v", entry, err)
	}
	listed := m.ListArchives().Groups[0].Items[0].ID
	if _, _, got, err := m.ReadArchive(listed); err != nil || !reflect.DeepEqual(got, msgs) {
		t.Fatalf("read listed ID: %v", err)
	}
	if _, got, err := m.RestoreArchive(listed); err != nil || !reflect.DeepEqual(got, msgs) {
		t.Fatalf("restore listed ID: %v", err)
	}
	legacy := protocol.DirectArchiveEntry{ID: "old..project/room_dev.." + strings.Repeat("\u754c", 14)[:40], Project: "old..project"}
	if err := m.sqlStore.SaveArchive(legacy, sess, msgs, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, got, err := m.ReadArchive(string([]rune(legacy.ID))); err != nil || !reflect.DeepEqual(got, msgs) {
		t.Fatalf("legacy archive: %v", err)
	}
}
