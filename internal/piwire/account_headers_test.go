package piwire

import (
	"net/http"
	"reflect"
	"testing"
)

func TestWSHeadersExcludeLocalSIWCIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, accountID, want string
		siwc                  bool
	}{
		{"absent", "", "", false},
		{"local email", "chatgpt:user@example.com", "", true},
		{"local UUID", "chatgpt:00000000-0000-4000-8000-000000000000", "", true},
		{"case and whitespace", "  ChatGPT:user@example.com  ", "", true},
		{"credential workspace", "acct-1", "acct-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := BuildWSHeaders(HeaderOptions{AccessToken: "primary-token", AccountID: tc.accountID, SessionID: "session"})
			if got := headers.Get("chatgpt-account-id"); got != tc.want {
				t.Fatalf("upstream account ID = %q, want %q", got, tc.want)
			}
			if tc.want == "" {
				if _, present := headers[http.CanonicalHeaderKey("chatgpt-account-id")]; present {
					t.Fatal("local or empty account identity left an empty upstream header")
				}
			}
			if headers.Get("Authorization") != "Bearer primary-token" || headers.Get("session-id") != "session" || headers.Get("User-Agent") != DefaultUserAgent() {
				t.Fatal("account identity filtering changed unrelated WS headers")
			}
			beta, originator := BetaWebSocket, DefaultOriginator
			if tc.siwc {
				beta, originator = "", ""
			}
			if headers.Get("OpenAI-Beta") != beta || headers.Get("originator") != originator {
				t.Fatal("WS handshake did not select the credential's header policy")
			}
		})
	}
}

func TestSanitizeAccountHeadersPreservesOtherCredentialPolicy(t *testing.T) {
	headers := http.Header{
		"chatgpt-account-id": {"chatgpt:user@example.com"},
		"ChatGPT-Account-ID": {"ChatGPT:local", "acct-1"},
		"Authorization":      {"Bearer primary-token"},
		"Originator":         {"custom-originator"},
	}
	SanitizeAccountHeaders(headers, "acct-1")
	want := http.Header{
		"ChatGPT-Account-ID": {"acct-1"},
		"Authorization":      {"Bearer primary-token"},
		"Originator":         {"custom-originator"},
	}
	if !reflect.DeepEqual(headers, want) {
		t.Fatalf("filtered headers = %#v, want %#v", headers, want)
	}
}
