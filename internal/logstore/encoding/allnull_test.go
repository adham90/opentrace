package encoding

import "testing"

// TestAllNullSparseColumnsStoreNothing: a column with no values stores only
// its two counts, and still decodes to all nulls through every reader.
func TestAllNullSparseColumnsStoreNothing(t *testing.T) {
	const n = 5000
	rows := []int{0, 17, n - 1, n + 3}
	scratch := new([]byte)

	data := SparseStrings(make([]string, n))
	if len(data) != 8 {
		t.Fatalf("all-null strings: %d bytes, want 8", len(data))
	}
	strs, err := UnsparseStrings(data, n, LenExtended)
	if err != nil || len(strs) != n || strs[17] != "" {
		t.Fatalf("UnsparseStrings: %d values, err %v", len(strs), err)
	}
	if at, err := UnsparseStringsAt(data, n, LenExtended, rows, scratch); err != nil || len(at) != len(rows) || at[1] != "" {
		t.Fatalf("UnsparseStringsAt: %v %v", at, err)
	}

	ints := SparseInt64(make([]*int64, n))
	if len(ints) != 8 {
		t.Fatalf("all-null ints: %d bytes, want 8", len(ints))
	}
	if vals, err := UnsparseInt64(ints, n); err != nil || len(vals) != n || vals[17] != nil {
		t.Fatalf("UnsparseInt64: %v", err)
	}
	if _, present, err := UnsparseInt64At(ints, n, rows, scratch); err != nil || present[1] {
		t.Fatalf("UnsparseInt64At: %v %v", present, err)
	}

	bools := SparseBool(make([]*bool, n))
	if len(bools) != 8 {
		t.Fatalf("all-null bools: %d bytes, want 8", len(bools))
	}
	if vals, err := UnsparseBool(bools, n); err != nil || len(vals) != n || vals[17] != nil {
		t.Fatalf("UnsparseBool: %v", err)
	}
	if at, err := UnsparseBoolAt(bools, n, rows); err != nil || at[1] != nil {
		t.Fatalf("UnsparseBoolAt: %v %v", at, err)
	}

	blobs := SparseBytes(make([][]byte, n))
	if len(blobs) != 8 {
		t.Fatalf("all-null bytes: %d bytes, want 8", len(blobs))
	}
	if vals, err := UnsparseBytes(blobs, n); err != nil || len(vals) != n || vals[17] != nil {
		t.Fatalf("UnsparseBytes: %v", err)
	}
	if at, err := UnsparseBytesAt(blobs, n, rows, scratch); err != nil || at[1] != nil {
		t.Fatalf("UnsparseBytesAt: %v %v", at, err)
	}
}
