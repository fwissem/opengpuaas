package reservation

import (
	"testing"
	"time"
)

func TestParseReservationsPerNamespace(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "missing is the default", value: "", want: DefaultReservationsPerNamespace},
		{name: "zero is no limit", value: "0", want: 0},
		{name: "a value", value: "5", want: 5},
		{name: "the maximum", value: "10000", want: 10000},
		{name: "above the maximum", value: "10001", wantErr: true},
		{name: "negative", value: "-1", wantErr: true},
		{name: "not a number", value: "many", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseReservationsPerNamespace(tt.value)
			if (err != nil) != tt.wantErr || (err == nil && got != tt.want) {
				t.Errorf("ParseReservationsPerNamespace(%q) = %d, %v; want %d, error %v", tt.value, got, err, tt.want, tt.wantErr)
			}
		})
	}
	if DefaultReservationsPerNamespace != 100 || ParamReservationsPerNamespace != "reservationsPerNamespace" {
		t.Error("the default or the key changed")
	}
}

func TestParseWaitingPerTeam(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "missing is no count limit", value: "", want: 0},
		{name: "a value", value: "5", want: 5},
		{name: "the maximum", value: "10000", want: 10000},
		{name: "above the maximum", value: "10001", wantErr: true},
		{name: "negative", value: "-1", wantErr: true},
		{name: "not a number", value: "many", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseWaitingPerTeam(tt.value)
			if (err != nil) != tt.wantErr || (err == nil && got != tt.want) {
				t.Errorf("ParseWaitingPerTeam(%q) = %d, %v; want %d, error %v", tt.value, got, err, tt.want, tt.wantErr)
			}
		})
	}
	if ParamWaitingPerTeam != "waitingPerTeam" {
		t.Error("the key changed")
	}
}

func TestParseRefusedReservationTTL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "missing is the default", value: "", want: DefaultRefusedReservationTTL},
		{name: "the minimum", value: "1m", want: time.Minute},
		{name: "a value", value: "2h", want: 2 * time.Hour},
		{name: "the maximum", value: "168h", want: 168 * time.Hour},
		{name: "below the minimum", value: "59s", wantErr: true},
		{name: "zero never turns the deletion off", value: "0s", wantErr: true},
		{name: "above the maximum", value: "169h", wantErr: true},
		{name: "not a duration", value: "soon", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseRefusedReservationTTL(tt.value)
			if (err != nil) != tt.wantErr || (err == nil && got != tt.want) {
				t.Errorf("ParseRefusedReservationTTL(%q) = %s, %v; want %s, error %v", tt.value, got, err, tt.want, tt.wantErr)
			}
		})
	}
	if DefaultRefusedReservationTTL != 15*time.Minute || ParamRefusedReservationTTL != "refusedReservationTTL" {
		t.Error("the default or the key changed")
	}
}

func TestParseCreationsPerHour(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "missing is the default", value: "", want: DefaultCreationsPerHour},
		{name: "zero is no limit", value: "0", want: 0},
		{name: "a value", value: "3", want: 3},
		{name: "the maximum", value: "1000", want: 1000},
		{name: "above the maximum", value: "1001", wantErr: true},
		{name: "negative", value: "-1", wantErr: true},
		{name: "not a number", value: "thirty", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCreationsPerHour(tt.value)
			if (err != nil) != tt.wantErr || (err == nil && got != tt.want) {
				t.Errorf("ParseCreationsPerHour(%q) = %d, %v; want %d, error %v", tt.value, got, err, tt.want, tt.wantErr)
			}
		})
	}
	if DefaultCreationsPerHour != 30 || MaxCreationsPerHour != 1000 || ParamCreationsPerHour != "reservationCreationsPerHour" {
		t.Error("the default, the maximum or the key changed")
	}
}

// TestParseDurationFrom (decision 85): absent or Creation counts from the
// creation, today's rule; Reserved from the first hold; anything else is
// refused.
func TestParseDurationFrom(t *testing.T) {
	for in, want := range map[string]bool{"": false, "Creation": false, "Reserved": true} {
		if got, err := ParseDurationFrom(in); err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"reserved", "creation", "Placement", "true"} {
		if _, err := ParseDurationFrom(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if ParamDurationFrom != "reservationDurationFrom" {
		t.Error("the key changed")
	}
}
