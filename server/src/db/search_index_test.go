package db

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azukaar/plurality/src/search"
	"github.com/azukaar/plurality/src/utils"
)

// fakeEmbeddings answers /v1/embeddings with vectors of the given length and
// counts the calls.
func fakeEmbeddings(t *testing.T, dimension int, calls *atomic.Int32) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		vec := make([]float32, dimension)
		vec[0] = 1
		json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vec}}})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

const vectors = `SELECT COUNT(*) FROM vec_embeddings`
const pending = `SELECT COUNT(*) FROM search_meta WHERE key = 'rebuild_until'`

// legacyDB creates a database as older releases left it: a fixed 1536-wide
// table, no search_meta, one vector per message.
func legacyDB(t *testing.T, messages int) {
	t.Helper()
	userDataPath = t.TempDir()
	t.Cleanup(CloseAllUserDBs)
	search.Configure("text-embedding-3-small", 1536, 0)
	LiteLLMBaseURL = ""

	db, err := GetUserDB("u")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversations(id, last_message_at) VALUES ('c', '')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < messages; i++ {
		res, err := db.Exec(`INSERT INTO messages(conversation_id, seq, role, content) VALUES ('c', ?, 'user', '"hello there"')`, i)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if err := search.StoreEmbedding(db, "message", strconv.FormatInt(id, 10), make([]float32, 1536)); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec(`INSERT INTO messages(conversation_id, seq, role, content) VALUES ('c', 1000, 'tool', '"not searchable"')`)
	if _, err := db.Exec(`DROP TABLE search_meta`); err != nil {
		t.Fatal(err)
	}
	CloseAllUserDBs()
}

func TestLegacyIndexIsKeptForTheSameModel(t *testing.T) {
	legacyDB(t, 3)
	var calls atomic.Int32
	LiteLLMBaseURL = fakeEmbeddings(t, 1536, &calls)

	db, err := GetUserDB("u")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := count(t, db, vectors); n != 3 || calls.Load() != 0 {
		t.Fatalf("vectors=%d calls=%d, want 3 and 0", n, calls.Load())
	}
}

func TestModelChangeRebuildsTheIndex(t *testing.T) {
	legacyDB(t, 4)
	var calls atomic.Int32
	LiteLLMBaseURL = fakeEmbeddings(t, 768, &calls)
	search.Configure("local-embed", 768, 0)

	db, err := GetUserDB("u")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rebuild", func() bool { return count(t, db, pending) == 0 })
	if n := count(t, db, vectors); n != 4 {
		t.Fatalf("vectors=%d, want 4", n)
	}
	query := make([]float32, 768)
	query[0] = 1
	if hits, err := search.VectorSearch(db, query, "message", 10); err != nil || len(hits) != 4 {
		t.Fatalf("hits=%d err=%v, want 4", len(hits), err)
	}

	// Reopening with the same settings does nothing.
	CloseAllUserDBs()
	db, _ = GetUserDB("u")
	time.Sleep(100 * time.Millisecond)
	if calls.Load() != 4 || count(t, db, vectors) != 4 {
		t.Fatalf("calls=%d, want 4", calls.Load())
	}
}

func TestInterruptedRebuildResumes(t *testing.T) {
	legacyDB(t, 4)
	search.Configure("local-embed", 768, 0)
	db, err := GetUserDB("u") // LiteLLM not up: the rebuild stays queued
	if err != nil {
		t.Fatal(err)
	}
	if err := search.StoreEmbedding(db, "message", "4", make([]float32, 768)); err != nil { // one already done
		t.Fatal(err)
	}
	if count(t, db, pending) != 1 {
		t.Fatal("rebuild not queued")
	}
	CloseAllUserDBs()

	var calls atomic.Int32
	LiteLLMBaseURL = fakeEmbeddings(t, 768, &calls)
	db, _ = GetUserDB("u")
	waitFor(t, "the resumed rebuild", func() bool { return count(t, db, pending) == 0 })
	if calls.Load() != 3 || count(t, db, vectors) != 4 {
		t.Fatalf("calls=%d vectors=%d, want 3 and 4", calls.Load(), count(t, db, vectors))
	}
}

func TestWrongDimensionIsReported(t *testing.T) {
	var calls atomic.Int32
	url := fakeEmbeddings(t, 1024, &calls)
	search.Configure("local-embed", 768, 0)
	if _, err := search.GenerateEmbedding(url, "hello"); err == nil {
		t.Fatal("a 1024-wide vector was accepted for a 768-wide index")
	}
}

func TestLongMessagesAreShortened(t *testing.T) {
	legacyDB(t, 0)
	var sizes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input string }
		json.NewDecoder(r.Body).Decode(&body)
		sizes = append(sizes, len(body.Input))
		if len(body.Input) > 2500 {
			http.Error(w, "too large", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": make([]float32, 1536)}}})
	}))
	defer srv.Close()

	db, err := GetUserDB("u")
	if err != nil {
		t.Fatal(err)
	}
	search.EmbedMessage(db, srv.URL, 1, strings.Repeat("a", 20000))
	if n := count(t, db, vectors); n != 1 || len(sizes) != 3 {
		t.Fatalf("vectors=%d after requests of %v characters, want 1 after 3", n, sizes)
	}
}

func TestMessageText(t *testing.T) {
	want := "hello there"
	stored := marshalMessageContent(utils.NewTextContent(want))
	if stored == nil || messageText(*stored) != want {
		t.Fatalf("got %v", stored)
	}
}
