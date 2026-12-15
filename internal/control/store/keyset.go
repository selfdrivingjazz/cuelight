package store

import (
	"slices"

	"github.com/selfdrivingjazz/cuelight/internal/control/page"
)

// A previous-page query reads in reverse order from the first row. Both
// directions encode just one boundary, regardless of the number of pages.
func keyset(request page.PageRequest, resource, sortKey string) (page.Position, error) {
	if request.Cursor == "" {
		return page.Position{Resource: resource, Sort: sortKey, Order: request.Order}, nil
	}
	pos, err := page.DecodeCursor(request.Cursor)
	if err != nil || pos.Resource != resource || pos.Sort != sortKey || pos.Order != request.Order || pos.ID == "" {
		return page.Position{}, page.ErrCursorInvalid
	}
	return pos, nil
}

func pageDirection(pos page.Position) (operator, order string) {
	if (pos.Order == "desc") != pos.Backward {
		return "<", "DESC"
	}
	return ">", "ASC"
}

func keysetPage[T any](items []T, pos page.Position, firstValue, firstID, lastValue, lastID string, more bool) (page.Response[T], error) {
	var next, previous *string
	if pos.ID != "" && firstID != "" {
		token, err := page.EncodeCursor(page.Position{Resource: pos.Resource, Sort: pos.Sort, Order: pos.Order, Value: firstValue, ID: firstID, Backward: !pos.Backward})
		if err != nil {
			return page.Response[T]{}, err
		}
		previous = &token
	}
	if more {
		pos.Value, pos.ID = lastValue, lastID
		token, err := page.EncodeCursor(pos)
		if err != nil {
			return page.Response[T]{}, err
		}
		next = &token
	}
	if pos.Backward {
		slices.Reverse(items)
		next, previous = previous, next
	}
	return page.NewResponse(items, next, previous, next != nil), nil
}
