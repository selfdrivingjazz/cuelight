package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/page"
)

func TestPostgresSixPageKeysetsAndVideoReuse(t *testing.T) {
	s, db := newPostgresTestStore(t)
	rows := make([]struct {
		title, mediaType string
		size             int64
	}, 11)
	var want []string
	for i := range rows {
		rows[i].title = "Same"
		rows[i].mediaType = "video/mp4"
		rows[i].size = 12
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		want = append(want, id)
		if _, err := db.Exec(`INSERT INTO nodes (id,name,credential_state,event_epoch) VALUES ($1,'Same','active',$1)`, id); err != nil {
			t.Fatal(err)
		}
	}
	rows[0].mediaType = "image/png"
	seedListMedia(t, s, rows)
	for _, order := range []string{"asc", "desc"} {
		if order == "desc" {
			slices.Reverse(want)
		}
		walkKeysets(t, want, func(cursor string) (page.Response[media.Media], error) {
			return s.ListMedia(t.Context(), page.PageRequest{Cursor: cursor, Limit: 2, Sort: "title", Order: order}, media.MediaListFilter{})
		}, func(item media.Media) string { return item.ID })
		walkKeysets(t, want, func(cursor string) (page.Response[operatorapi.Node], error) {
			return NewOperatorAdapter(s).ListNodesPage(t.Context(), page.PageRequest{Cursor: cursor, Limit: 2, Sort: "name", Order: order})
		}, func(item operatorapi.Node) string { return item.ID })
	}
	for _, tc := range []struct{ digit, id string }{{"b", "00000000-0000-4000-8000-000000000011"}, {"1", ""}, {"f", ""}} {
		got, err := s.UploadedVideo(t.Context(), strings.Repeat(tc.digit, 64))
		if err != nil || got.ID != tc.id {
			t.Fatalf("digest %s: got %s, %v", tc.digit, got.ID, err)
		}
	}
}

func walkKeysets[T any](t *testing.T, want []string, list func(string) (page.Response[T], error), id func(T) string) {
	t.Helper()
	cursor := ""
	for step, offset := range []int{0, 2, 4, 6, 8, 10, 8, 6, 4, 2, 0} {
		p, err := list(cursor)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, v := range p.Items {
			got = append(got, id(v))
		}
		if !slices.Equal(got, want[offset:min(offset+2, len(want))]) || p.Page.HasMore != (offset < 10) || (p.Page.NextCursor != nil) != (offset < 10) || (p.Page.PreviousCursor != nil) != (offset > 0) {
			t.Fatalf("page at %d: %v (%+v)", offset, got, p.Page)
		}
		if step < 5 {
			cursor = *p.Page.NextCursor
		} else if offset > 0 {
			cursor = *p.Page.PreviousCursor
		}
	}
}
