package chunk

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"
)

// TestRowReadersMatchWholeColumnReaders pins the row-selective readers to the
// whole-column ones: for every column type, the value at each requested row
// must be exactly what the full decode holds there, including null rows, rows
// past the end and columns the chunk does not have.
func TestRowReadersMatchWholeColumnReaders(t *testing.T) {
	const n = 3000
	entries := make([]Entry, n)
	yes := true
	for i := range entries {
		e := Entry{ID: int64(1000 + i*3), Ts: int64(5_000_000 - i*7), ReceivedAt: int64(9_000 + i),
			Level: []string{"info", "warn", "error"}[i%3], Service: fmt.Sprintf("svc-%d", i%5),
			Message: fmt.Sprintf("message %d %s", i, string(make([]byte, i%40))), Env: "prod"}
		if i%4 == 0 {
			e.TraceID, e.Path, e.DurationMs, e.Body = fmt.Sprintf("t%d", i), "/p", i, []byte(fmt.Sprintf(`{"i":%d}`, i))
		}
		if i%9 == 0 {
			e.NPlusOne = &yes
		}
		if i%11 == 0 {
			e.Status = 200 + i%3
		}
		entries[i] = e
	}
	path := filepath.Join(t.TempDir(), "chunk_000.col")
	w, err := NewWriter(path, entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteAllColumns(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	rng := rand.New(rand.NewSource(7))
	for trial := 0; trial < 20; trial++ {
		rows := randomRows(rng, n+5)
		checkRowReaders(t, r, rows)
	}
	checkRowReaders(t, r, nil)
	checkRowReaders(t, r, []int{0, n - 1, n, n + 10})
}

func randomRows(rng *rand.Rand, limit int) []int {
	var rows []int
	for row := 0; row < limit; row++ {
		if rng.Intn(50) == 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func pick[T any](full []T, rows []int) []T {
	out := make([]T, len(rows))
	for k, row := range rows {
		if row < len(full) {
			out[k] = full[row]
		}
	}
	return out
}

func checkRowReaders(t *testing.T, r *Reader, rows []int) {
	t.Helper()
	same := func(name string, got, want any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s rows %v: got %v, want %v", name, rows, got, want)
		}
	}
	for _, name := range []string{"id", "received_at"} {
		full, _ := r.ReadDeltaInt64(name)
		got, err := r.ReadDeltaInt64At(name, rows)
		same(name, got, pick(full, rows), err)
	}
	fullTs, _ := r.ReadZstdInt64("ts")
	gotTs, err := r.ReadZstdInt64At("ts", rows)
	same("ts", gotTs, pick(fullTs, rows), err)

	fullLevel, _ := r.ReadDictBitpack("level")
	gotLevel, err := r.ReadDictBitpackAt("level", rows)
	same("level", gotLevel, pick(fullLevel, rows), err)

	for _, name := range []string{"service", "env", "kind"} {
		full, _ := r.ReadDictZstd(name)
		got, err := r.ReadDictZstdAt(name, rows)
		same(name, got, pick(full, rows), err)
	}
	fullMsg, _ := r.ReadZstdBlockStrings("message")
	gotMsg, err := r.ReadZstdBlockStringsAt("message", rows)
	same("message", gotMsg, pick(fullMsg, rows), err)

	for _, name := range []string{"trace_id", "path", "status", "not_a_column"} {
		full, _ := r.ReadSparseStrings(name)
		got, err := r.ReadSparseStringsAt(name, rows)
		same(name, got, pick(full, rows), err)
	}
	checkSparseIntRows(t, r, rows)

	fullBool, _ := r.ReadSparseBool("n_plus_one")
	gotBool, err := r.ReadSparseBoolAt("n_plus_one", rows)
	same("n_plus_one", gotBool, pick(fullBool, rows), err)

	fullBody, _ := r.ReadSparseBytes("body")
	gotBody, err := r.ReadSparseBytesAt("body", rows)
	same("body", gotBody, pick(fullBody, rows), err)
}

func checkSparseIntRows(t *testing.T, r *Reader, rows []int) {
	t.Helper()
	full, _ := r.ReadSparseInt64("duration_ms")
	got, err := r.ReadSparseInt64At("duration_ms", rows)
	if err != nil {
		t.Fatalf("duration_ms: %v", err)
	}
	for k, row := range rows {
		var want *int64
		if row < len(full) {
			want = full[row]
		}
		if (want != nil) != got.Present[k] || (want != nil && *want != got.Values[k]) {
			t.Fatalf("duration_ms row %d: got (%d,%v), want %v", row, got.Values[k], got.Present[k], want)
		}
	}
}
