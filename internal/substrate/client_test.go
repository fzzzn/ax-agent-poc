package substrate

import (
	"strings"
	"testing"
)

func TestParseEnvoyLogs(t *testing.T) {
	raw := `
[egress] authority=151.101.192.223:443 peer_san=spiffe://substrate-actor.local/worker-for-actor/default/th-111 peer_serial=abc protocol=HTTP/2 code=200 flags=- up_bytes=120 down_bytes=450
{"leg":"mitm","time":"2026-12-03T06:00:00Z","actor":"spiffe://substrate-actor.local/worker-for-actor/default/th-111","sni":"evil.example.com","authority":"evil.example.com","method":"GET","path":"/","protocol":"HTTP/1.1","status":403,"flags":"-","duration_ms":3,"bytes_sent":0,"bytes_rcvd":64}
{"leg":"mitm","time":"2026-12-03T06:01:00Z","actor":"spiffe://substrate-actor.local/worker-for-actor/team-b/th-222","sni":"api.github.com","authority":"api.github.com","method":"GET","path":"/user","protocol":"HTTP/2","status":200,"flags":"-","duration_ms":25,"bytes_sent":100,"bytes_rcvd":900}
`
	evs := ParseEnvoyLogs(raw, "default", "th-111", 10)
	if len(evs) != 2 {
		t.Fatalf("len(evs) = %d, want 2: %+v", len(evs), evs)
	}
	// Newest first.
	if evs[0].Leg != "mitm" || evs[0].Allowed || evs[0].SNI != "evil.example.com" || evs[0].Status != "403" {
		t.Fatalf("unexpected newest event: %+v", evs[0])
	}
	if evs[1].Leg != "connect" || !evs[1].Allowed || evs[1].BytesRcvd != 450 {
		t.Fatalf("unexpected connect event: %+v", evs[1])
	}
}

func TestParseCredentialSecretsListRedactsValues(t *testing.T) {
	raw := []byte(`{
		"items": [
			{
				"metadata": {"name": "nine-router-creds", "namespace": "ax-system"},
				"data": {"OPENAI_API_KEY": "c3VwZXItc2VjcmV0LXZhbHVl", "GITHUB_TOKEN": "Z2hwX3NlY3JldA=="}
			}
		]
	}`)
	refs, err := ParseCredentialSecretsList(raw)
	if err != nil {
		t.Fatalf("ParseCredentialSecretsList: %v", err)
	}
	if len(refs) != 1 || len(refs[0].Keys) != 2 {
		t.Fatalf("unexpected refs: %+v", refs)
	}
	if refs[0].Keys[0] != "GITHUB_TOKEN" || refs[0].Keys[1] != "OPENAI_API_KEY" {
		t.Fatalf("expected sorted keys, got %+v", refs[0].Keys)
	}
	for _, u := range refs[0].URIs {
		if strings.Contains(u, "c3VwZXIt") || strings.Contains(u, "Z2hwX3") {
			t.Fatalf("secret value leaked into URI: %s", u)
		}
	}
}
