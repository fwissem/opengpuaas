package notify

import (
	"slices"
	"strings"
	"time"
)

const (
	// noticePlaces is what reservation notices may hold of queueSize.
	noticePlaces = queueSize - maintenanceReserve
	// teamPlaces bounds the waiting notices of one team.
	teamPlaces = noticePlaces / 3
	// expiryEvery is the shortest time between two expiry warnings of one
	// reservation: moving its end is a user's edit, without a limit.
	expiryEvery = time.Hour

	kindExpirySoon = "expiry_soon"
)

// noticeQueue holds the reservation notices that wait, by team. Users make
// these notices, so one team must never cost another its own: the teams are
// served in turn, and when every place is taken the team that waits with the
// most gives one up. At most one notice waits per reservation and event, the
// newest. Every notice that is not sent is counted. Its caller locks.
type noticeQueue struct {
	teams map[string][]Event
	// order lists the teams with a waiting notice, the next to serve first.
	order []string
	size  int
	// warned is when an expiry warning of a reservation, by UID, was posted.
	warned map[string]time.Time
}

// reservation is the UID in the cause.
func (e Event) reservation() string {
	uid, _, _ := strings.Cut(e.Cause, "\x00")
	return uid
}

// add queues e. full tells that the whole queue, the maintenance warnings
// included, has no place left.
func (q *noticeQueue) add(e Event, full bool) {
	waiting := q.teams[e.Team]
	if i := slices.IndexFunc(waiting, func(o Event) bool { return o.Kind == e.Kind && o.reservation() == e.reservation() }); i >= 0 {
		count(waiting[i], ResultWithdrawn)
		waiting[i] = e
		return
	}
	if len(waiting) >= teamPlaces || (full || q.size >= noticePlaces) && !q.makePlace(len(waiting)+1) {
		count(e, ResultDropped)
		return
	}
	if q.teams == nil {
		q.teams = map[string][]Event{}
	}
	if len(waiting) == 0 {
		q.order = append(q.order, e.Team)
	}
	q.teams[e.Team] = append(waiting, e)
	q.size++
}

// makePlace drops the newest notice of the team that waits with the most,
// for a team that would wait with want. It refuses when no team waits with
// more than that: the arriving notice is then the one to drop.
func (q *noticeQueue) makePlace(want int) bool {
	var most string
	for _, team := range q.order {
		if len(q.teams[team]) > len(q.teams[most]) {
			most = team
		}
	}
	last := len(q.teams[most]) - 1
	if last+1 <= want {
		return false
	}
	count(q.teams[most][last], ResultDropped)
	q.remove(most, last)
	return true
}

// next takes the first notice that may be sent at now, of the teams in turn.
// An expiry warning stays while its reservation had one within expiryEvery.
func (q *noticeQueue) next(now time.Time) (Event, bool) {
	for uid, at := range q.warned {
		if now.Sub(at) >= expiryEvery {
			delete(q.warned, uid)
		}
	}
	for _, team := range q.order {
		for i, e := range q.teams[team] {
			if _, held := q.warned[e.reservation()]; held && e.Kind == kindExpirySoon {
				continue
			}
			q.remove(team, i)
			if len(q.teams[team]) > 0 { // to the end of the turn
				q.order = append(slices.DeleteFunc(q.order, func(t string) bool { return t == team }), team)
			}
			return e, true
		}
	}
	return Event{}, false
}

func (q *noticeQueue) remove(team string, i int) {
	q.size--
	q.teams[team] = slices.Delete(q.teams[team], i, i+1)
	if len(q.teams[team]) == 0 {
		delete(q.teams, team)
		q.order = slices.DeleteFunc(q.order, func(t string) bool { return t == team })
	}
}

// posting notes that e is about to leave, for expiryEvery.
func (q *noticeQueue) posting(e Event, now time.Time) {
	if e.Kind != kindExpirySoon {
		return
	}
	if q.warned == nil {
		q.warned = map[string]time.Time{}
	}
	q.warned[e.reservation()] = now
}
