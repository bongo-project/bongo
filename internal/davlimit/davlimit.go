// Package davlimit bounds what CalDAV and CardDAV requests may cost the server.
// go-webdav collects a whole answer in memory before it writes any of it, and
// one request can name many objects, or one object many times, so the size of
// the request says nothing about the size of the answer. The limits are per
// request, per user and per process:
//
//   - a user runs at most MaxPerUser requests at once; more wait their turn;
//   - a PROPFIND or REPORT names a bounded number of properties, filters and
//     hrefs, and a stored object has a bounded size (Request.Inspect);
//   - the backends charge every object they hand to go-webdav (Charge), and are
//     refused beyond the limits.
package davlimit

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/emersion/go-webdav"
)

const (
	// MaxObjectBytes is the largest calendar object or contact a client may
	// store. It leaves room for a contact photo.
	MaxObjectBytes = 4 << 20
	// maxObjectCost is the same limit in units of Cost, for an object made of
	// very many short lines.
	maxObjectCost = 16 << 20

	// MaxPerUser is how many DAV requests of one user run at once.
	MaxPerUser = 4
	// slotWait is how long a request waits for its turn.
	slotWait = 10 * time.Second
	// maxDuration ends the work of a request. The web server's write timeout
	// is 60 seconds, so nothing later would reach the client.
	maxDuration = 60 * time.Second

	// maxHrefs bounds a multiget. Clients ask for tens to hundreds at a time.
	maxHrefs = 5000
	// maxElements bounds the other elements of a PROPFIND or REPORT, maxFilters
	// the component filters among them, and maxNameLen each name.
	maxElements = 200
	maxFilters  = 10
	maxNameLen  = 256

	// The limits on what is held for answers, in units of Cost.
	requestCost = 64 << 20
	userCost    = 128 << 20
	processCost = 256 << 20
)

var (
	errAnswerTooLarge = errors.New("the answer is too large: ask for fewer objects")
	errServerBusy     = errors.New("server busy, try again later")
)

// Cost estimates the memory a stored iCalendar or vCard object takes while it
// is decoded and written into an answer. Every property is a structure of its
// own, so an object of many short lines costs far more than its length. A
// folded line continues a property and does not count.
func Cost(raw []byte) int64 {
	lines := bytes.Count(raw, []byte("\n")) - bytes.Count(raw, []byte("\n ")) - bytes.Count(raw, []byte("\n\t"))
	return int64(len(raw)) + 256*int64(lines) + 64*int64(bytes.Count(raw, []byte(";")))
}

// Limiter holds the limits of one process.
type Limiter struct {
	mu    sync.Mutex
	used  int64
	users map[string]*user
	wait  time.Duration
}

type user struct {
	slots chan struct{}
	// refs counts the requests that run or wait; the entry goes with the last.
	refs int
	used int64
}

// New creates a Limiter.
func New() *Limiter {
	return &Limiter{users: map[string]*user{}, wait: slotWait}
}

// Request is one admitted request.
type Request struct {
	l      *Limiter
	userID string
	cancel context.CancelFunc
	used   int64
	// perObject is charged for each object on top of its own cost: the
	// properties the answer repeats for it.
	perObject int64
	// noData says the answer carries no calendar or contact data.
	noData bool
}

type ctxKey struct{}

// Enter waits for a free slot of the user and returns r with the request in its
// context. When it reports false the answer has been written. The caller must
// call the returned function when the request is over. A nil Limiter admits
// everything.
func (l *Limiter) Enter(w http.ResponseWriter, r *http.Request, userID string) (*http.Request, func(), bool) {
	if l == nil {
		return r, func() {}, true
	}
	l.mu.Lock()
	u := l.users[userID]
	if u == nil {
		u = &user{slots: make(chan struct{}, MaxPerUser)}
		l.users[userID] = u
	}
	u.refs++
	l.mu.Unlock()

	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case u.slots <- struct{}{}:
	case <-timer.C:
		l.leave(userID, u, 0)
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Too many requests at once, try again later", http.StatusServiceUnavailable)
		return r, nil, false
	case <-r.Context().Done():
		l.leave(userID, u, 0)
		return r, nil, false
	}

	ctx, cancel := context.WithTimeout(r.Context(), maxDuration)
	req := &Request{l: l, userID: userID, cancel: cancel, perObject: 256}
	done := func() {
		cancel()
		<-u.slots
		l.leave(userID, u, req.used)
	}
	return r.WithContext(context.WithValue(ctx, ctxKey{}, req)), done, true
}

func (l *Limiter) leave(userID string, u *user, used int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used -= used
	u.used -= used
	if u.refs--; u.refs == 0 {
		delete(l.users, userID)
	}
}

func from(ctx context.Context) *Request {
	req, _ := ctx.Value(ctxKey{}).(*Request)
	return req
}

// WantsData reports whether the answer may carry calendar or contact data. It
// is true when the request was not inspected.
func WantsData(ctx context.Context) bool {
	req := from(ctx)
	return req == nil || !req.noData
}

// Charge accounts for one object of the given cost in the answer. Its error is
// a DAV error: 507 when this answer is too large, 503 when the user or the
// server holds too much at the moment. The charge ends with the request.
func Charge(ctx context.Context, cost int64) error {
	req := from(ctx)
	if req == nil {
		return nil
	}
	cost += req.perObject
	l := req.l
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.users[req.userID]
	if req.used+cost > requestCost {
		return webdav.NewHTTPError(http.StatusInsufficientStorage, errAnswerTooLarge)
	}
	if u.used+cost > userCost || l.used+cost > processCost {
		return webdav.NewHTTPError(http.StatusServiceUnavailable, errServerBusy)
	}
	req.used += cost
	u.used += cost
	l.used += cost
	return nil
}

// Inspect checks the body of a request that Enter admitted, before go-webdav
// parses it, and reads from it what the answer will hold. When it reports false
// the refusal has been written.
func Inspect(w http.ResponseWriter, r *http.Request, body []byte) bool {
	req := from(r.Context())
	if req == nil {
		return true
	}
	switch r.Method {
	case http.MethodPut:
		if len(body) > MaxObjectBytes || Cost(body) > maxObjectCost {
			http.Error(w, fmt.Sprintf("The object is too large: at most %d MiB", MaxObjectBytes>>20), http.StatusRequestEntityTooLarge)
			return false
		}
	case "PROPFIND", "REPORT", "PROPPATCH", "MKCOL", "MKCALENDAR":
		q, err := scan(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return false
		}
		req.perObject = 256 + 64*int64(q.elements)
		// A PROPFIND without a body asks for all properties.
		req.noData = q.elements > 0 && !q.data
	}
	return true
}

type query struct {
	elements int
	data     bool
}

// scan counts the elements of a request body. A body that is not well-formed is
// left to go-webdav, which reads no further than scan did.
func scan(body []byte) (query, error) {
	var q query
	hrefs, filters := 0, 0
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return q, nil
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if len(el.Name.Local) > maxNameLen || len(el.Name.Space) > maxNameLen {
			return q, errors.New("an element name is too long")
		}
		if el.Name.Local == "href" {
			if hrefs++; hrefs > maxHrefs {
				return q, fmt.Errorf("too many objects in one request: at most %d", maxHrefs)
			}
			continue
		}
		if q.elements++; q.elements > maxElements {
			return q, fmt.Errorf("too many elements in one request: at most %d", maxElements)
		}
		switch el.Name.Local {
		case "comp-filter":
			if filters++; filters > maxFilters {
				return q, fmt.Errorf("too many component filters in one request: at most %d", maxFilters)
			}
		case "calendar-data", "address-data", "allprop":
			q.data = true
		}
	}
}
