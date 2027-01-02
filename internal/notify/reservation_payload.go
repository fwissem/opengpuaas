package notify

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Keep this type independent of the maintenance and budget contracts.
type reservationPayload struct {
	Version string `json:"version"`
	ID      string `json:"id"`
	Event   string `json:"event"`
	Team    string `json:"team"`
	Pool    string `json:"pool"`
	When    string `json:"when"`
	Count   int    `json:"count"`
	Text    string `json:"text"`
}

// The reasons reach the log and the Warning event: they say which name to
// change and never repeat it.
var (
	errReservationNotice = errors.New("invalid reservation notice")
	errTeamName          = errors.New("the team name is empty, too long or holds a character that is not sent")
	errPoolName          = errors.New("the pool name is empty, too long or holds a character that is not sent")
)

// Receivers may interpret markup, mentions and control characters after
// decoding JSON. Allow the punctuation of ordinary names, but refuse what
// starts a mention, a link, code or a tag rather than rewriting an exact
// routing key. A bare host name still passes: the guide says to show the
// text as plain text, link previews off.
func plainNoticeLabel(s string, limit int) bool {
	if len(s) > limit*utf8.UTFMax || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > limit {
		return false
	}
	if strings.Contains(s, "](") || strings.Contains(s, "://") {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Pd, r) && !strings.ContainsRune(" .()+_/,&'\u2019:#[]", r) {
			return false
		}
	}
	return true
}

func (e Event) reservationBody() ([]byte, error) {
	if len(e.Cause) > 512 || strings.TrimSpace(e.Cause) == "" || e.From.IsZero() {
		return nil, errReservationNotice
	}
	if !plainNoticeLabel(e.Team, 253) {
		return nil, errTeamName
	}
	if !plainNoticeLabel(e.Pool, 128) {
		return nil, errPoolName
	}
	at := e.From.UTC()
	if at.Year() < 1 || at.Year() > 9999 {
		return nil, errReservationNotice
	}
	when := at.Format(time.RFC3339)
	where := " for team " + e.Team + " in pool " + e.Pool
	var text string
	switch e.Kind {
	case kindExpirySoon:
		text = "A reservation" + where + " ends soon at " + when + "."
	case "stop_time":
		text = "A reservation" + where + " reached its stop time at " + when + "."
	case "request_served":
		text = "A waiting request" + where + " received a GPU at " + when + "."
	case "idle_warning":
		text = "A reservation" + where + " was flagged: no GPU use seen since " + when + "."
	default:
		return nil, errReservationNotice
	}
	body, err := json.Marshal(reservationPayload{
		Version: "v1", ID: e.ID(), Event: e.Kind, Team: e.Team, Pool: e.Pool, When: when, Count: 1, Text: text,
	})
	if err != nil || len(body) > maxBody {
		return nil, errReservationNotice
	}
	return body, nil
}
