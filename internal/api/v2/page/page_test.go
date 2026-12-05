package page

import (
	"errors"
	"slices"
	"testing"
)

func TestPage(t *testing.T) {
	key := func(v string) string { return v }
	values := []string{"a", "b", "c"}
	first, err := Of(values, Request{Size: 2}, key)
	if err != nil || !slices.Equal(first.Items, []string{"a", "b"}) {
		t.Fatalf("first page = %v, %v", first, err)
	}
	req := Request{Size: MaxSize + 1, Cursor: first.Next}
	if start, err := req.Start(); err != nil || start != "b" || req.Fetch() != MaxSize+1 {
		t.Fatalf("cursor start = %q, fetch = %d, err = %v", start, req.Fetch(), err)
	}
	last, err := Of(values, req, key)
	if err != nil || !slices.Equal(last.Items, []string{"c"}) || last.Next != "" {
		t.Fatalf("last page = %v, %v", last, err)
	}
	for _, cursor := range []string{"!", "YWJj", encode("missing")} {
		if _, err := Of(values, Request{Cursor: cursor}, key); !errors.Is(err, ErrBadCursor) {
			t.Errorf("cursor %q: %v", cursor, err)
		}
	}
	if req := (Request{}); req.Limit() != DefaultSize {
		t.Fatalf("default page size = %d", req.Limit())
	}
}
