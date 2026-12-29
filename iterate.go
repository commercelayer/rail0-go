package rail0

import (
	"errors"
	"fmt"
	"iter"
)

// errAllWithPage refuses a page number on the All iterators, which walk by cursor.
var errAllWithPage = errors.New("rail0: All walks by cursor and takes no Page; set After to start from a cursor")

// allByCursor yields every row from the cursor `after` on, one page at a time and only as
// the caller consumes them. An error is yielded once, with a zero row, and ends the walk.
//
// A walk must never end early without saying so, nor run forever: a next page offered by
// page number (a gateway without cursor paging on this list) and a cursor already
// followed are both errors.
func allByCursor[T any](after string, page func(after string) (*PaginatedResponse[T], error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		seen := map[string]bool{after: true}
		for cursor := after; ; {
			p, err := page(cursor)
			if err != nil {
				yield(zero, err)
				return
			}
			for _, row := range p.Data {
				if !yield(row, nil) {
					return
				}
			}
			next := p.Meta.NextCursor
			if next == "" {
				if p.Meta.Links.Next != "" {
					yield(zero, errors.New("rail0: the gateway offers more rows but no cursor, so the walk is incomplete"))
				}
				return
			}
			if seen[next] {
				yield(zero, fmt.Errorf("rail0: the gateway returned the cursor %q twice, so the walk is incomplete", next))
				return
			}
			seen[next] = true
			cursor = next
		}
	}
}

// failedSeq is an iterator that yields err and nothing else.
func failedSeq[T any](err error) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		yield(zero, err)
	}
}
