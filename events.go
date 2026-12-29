package rail0

import (
	"context"
	"iter"
	"net/url"
	"strconv"
	"strings"
)

// EventsService reads the account's event feed (GET /events, JWT, own account
// only): the events the gateway announces — the webhook topics — as a list to
// POLL, whether or not a webhook subscribes to them. Each item is the body a
// webhook delivery of that event POSTs, with the same id: dedupe on it.
//
// How to poll: keep the ID of the last event handled and pass it as After. Pages
// are OLDEST FIRST. Meta.NextCursor is set when more are waiting — ask again at
// once with it; when it is empty, wait and ask again later with the last ID.
// Events are kept 30 days and appear about two seconds after they happen.
type EventsService struct {
	http *httpClient
}

// ListEventsParams are the filters of EventsService.List. All optional.
type ListEventsParams struct {
	// After is the ID of the last event already handled: the page starts right
	// after it. Empty starts from the oldest event kept (or from Since). The
	// previous page's Meta.NextCursor when one was returned.
	After string
	// Since starts from the events recorded at or after this time (ISO-8601): a
	// first call that does not want the backlog.
	Since string
	// Topics keeps only these webhook topics (sent comma-separated).
	Topics []string
	// PerPage is the page size; 0 = the server default.
	PerPage int
}

// All iterates over the account's events, oldest first, from After (or Since, or the
// oldest event kept) until it has caught up, reading one page at a time. Keep the ID of
// the last event handled and pass it as After the next time. An error is yielded once and
// ends the walk.
func (s *EventsService) All(ctx context.Context, params ...ListEventsParams) iter.Seq2[Event, error] {
	var p ListEventsParams
	if len(params) > 0 {
		p = params[0]
	}
	return allByCursor(p.After, func(after string) (*PaginatedResponse[Event], error) {
		q := p
		q.After = after
		return s.List(ctx, q)
	})
}

// List returns one page of the account's events, oldest first.
func (s *EventsService) List(ctx context.Context, params ...ListEventsParams) (*PaginatedResponse[Event], error) {
	path := "/events"
	if len(params) > 0 {
		p := params[0]
		q := url.Values{}
		if p.After != "" {
			q.Set("after", p.After)
		}
		if p.Since != "" {
			q.Set("since", p.Since)
		}
		if len(p.Topics) > 0 {
			q.Set("topic", strings.Join(p.Topics, ","))
		}
		if p.PerPage > 0 {
			q.Set("per_page", strconv.Itoa(p.PerPage))
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
	}
	var data []Event
	hdr, err := s.http.getList(ctx, path, &data)
	if err != nil {
		return nil, err
	}
	return &PaginatedResponse[Event]{Data: data, Meta: pageMetaFromHeaders(hdr)}, nil
}
