package reservation

import "testing"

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
