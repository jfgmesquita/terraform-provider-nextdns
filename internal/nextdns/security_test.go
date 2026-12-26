package nextdns

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func TestUpdateSecurityLeavesOutIgnoredFields(t *testing.T) {
	client := newTestClient(t, http.StatusNoContent, "", func(r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/profiles/abc123/security" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		// NextDNS rejects fields it does not know, so sending these would
		// break every update if it removed them.
		for _, field := range []string{"dga", "idnHomographs", "typosquatting", "tlds"} {
			if _, ok := body[field]; ok {
				t.Errorf("body has %q, want it left out", field)
			}
		}
		if body["algorithmicallyGeneratedDomains"] != true {
			t.Errorf("algorithmicallyGeneratedDomains = %v, want true", body["algorithmicallyGeneratedDomains"])
		}
	})

	security := &Security{AlgorithmicallyGeneratedDomains: true}
	if err := client.UpdateSecurity(t.Context(), "abc123", security); err != nil {
		t.Fatal(err)
	}
}

func TestGetSecurity(t *testing.T) {
	body := `{"data":{"cryptojacking":true,"csam":false,"highRiskTlds":true,"dga":true,"tlds":[{"id":"zip"}]}}`
	client := newTestClient(t, http.StatusOK, body, nil)

	security, err := client.GetSecurity(t.Context(), "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if !security.Cryptojacking || security.CSAM || !security.HighRiskTLDs {
		t.Errorf("security = %+v", security)
	}
}
