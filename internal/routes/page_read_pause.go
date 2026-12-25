package routes

import (
	"strings"
	"sync/atomic"
	"time"

	"github.com/kombifyio/homelab/pkg/httpx"
)

// pageReadPauseFor bounds what a page read costs while the database keeps
// failing it: without a pause every request reads the page and then all parts.
const pageReadPauseFor = 5 * time.Second

// pageReadPause lets this process skip a page read for a moment after the
// database itself failed one. It holds a time and nothing else, and it only
// chooses between two ways to read the same data: the separate reads answer
// meanwhile, each for its own caller. A refused access, a caller that left, a
// deadline and a fault in one home's data say nothing about the next request
// and never pause it.
type pageReadPause struct{ until atomic.Int64 }

func (p *pageReadPause) active() bool {
	return p != nil && time.Now().UnixNano() < p.until.Load()
}

func (p *pageReadPause) note(err error) {
	if p != nil && databaseFailedPageRead(err) {
		p.until.Store(time.Now().Add(pageReadPauseFor).UnixNano())
	}
}

// databaseFailedPageRead names the PostgreSQL error classes every caller meets:
// a statement that does not fit the schema (42, but never 42501, a refused
// privilege), exhausted resources (53), a server going down (57P) and internal
// errors (XX).
func databaseFailedPageRead(err error) bool {
	state, found := strings.CutPrefix(httpx.DependencyFailureClass(err), "sqlstate_")
	if !found || state == "42501" {
		return false
	}
	for _, class := range []string{"42", "53", "57p", "xx"} {
		if strings.HasPrefix(state, class) {
			return true
		}
	}
	return false
}
