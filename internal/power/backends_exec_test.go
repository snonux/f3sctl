package power

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"git.buetow.org/f3sctl/internal/power/infra"
)

func TestShellyStatusAndSettleRequireBooleanOutput(t *testing.T) {
	for _, tc := range []struct {
		name, body  string
		on, wantErr bool
	}{
		{"missing", `{}`, false, true},
		{"null", `{"output":null}`, false, true},
		{"string", `{"output":"false"}`, false, true},
		{"number", `{"output":0}`, false, true},
		{"malformed", `{"output":`, false, true},
		{"off", `{"output":false}`, false, false},
		{"on", `{"output":true}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/rpc/Switch.Set", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"was_on":true}`)
			})
			mux.HandleFunc("/rpc/Switch.GetStatus", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			plug := &infra.ShellyClient{
				IP:       srv.Listener.Addr().String(),
				Password: func() (string, error) { return "test", nil },
			}

			got, err := plug.Status(t.Context())
			if (err != nil) != tc.wantErr || (err == nil && got != tc.on) {
				t.Errorf("Status() = (%t, %v), want on=%t, wantErr=%t", got, err, tc.on, tc.wantErr)
			}
			got, err = settleShelly(t.Context(), plug, tc.on)
			if (err != nil) != tc.wantErr || (err == nil && got != tc.on) {
				t.Errorf("settleShelly(%t) = (%t, %v), want on=%t, wantErr=%t", tc.on, got, err, tc.on, tc.wantErr)
			}
		})
	}
}
