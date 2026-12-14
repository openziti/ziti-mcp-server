package auth

import (
	"encoding/json"
	"testing"
)

func TestFlexIntUnmarshal(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    flexInt
		wantErr bool
	}{
		{"number", `{"expires_in":900,"interval":5}`, 900, false},
		{"string (Entra ID)", `{"expires_in":"900","interval":"5"}`, 900, false},
		{"null", `{"expires_in":null}`, 0, false},
		{"missing", `{}`, 0, false},
		{"non-numeric string", `{"expires_in":"abc"}`, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got struct {
				ExpiresIn flexInt `json:"expires_in"`
				Interval  flexInt `json:"interval"`
			}
			err := json.Unmarshal([]byte(tt.in), &got)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && got.ExpiresIn != tt.want {
				t.Errorf("ExpiresIn = %d, want %d", got.ExpiresIn, tt.want)
			}
		})
	}
}
