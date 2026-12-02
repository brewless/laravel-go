package brewless

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type vectors struct {
	Derivations []struct {
		ApplicationKey string `json:"application_key"`
		Environment    string `json:"environment"`
		SigningKey     string `json:"signing_key"`
	} `json:"derivations"`
	Envelopes []struct {
		ApplicationKey string `json:"application_key"`
		Environment    string `json:"environment"`
		Queue          string `json:"queue"`
		Attempts       int    `json:"attempts"`
		SignedAt       int64  `json:"signed_at"`
		AvailableAt    int64  `json:"available_at"`
		Payload        string `json:"payload"`
		Signature      string `json:"signature"`
	} `json:"envelopes"`
}

func TestTheSharedVectorsHold(t *testing.T) {
	read, err := os.ReadFile("testdata/signatures.json")
	if err != nil {
		t.Fatal(err)
	}
	var shared vectors
	if err := json.Unmarshal(read, &shared); err != nil {
		t.Fatal(err)
	}

	for _, d := range shared.Derivations {
		if key, _ := DeriveSigningKey(d.ApplicationKey, d.Environment); key.key != d.SigningKey {
			t.Errorf("%q %q: %s", d.ApplicationKey, d.Environment, key.key)
		}
	}
	for _, e := range shared.Envelopes {
		key, _ := DeriveSigningKey(e.ApplicationKey, e.Environment)
		signed := Envelope{Payload: e.Payload, Queue: e.Queue, Attempts: e.Attempts, AvailableAt: e.AvailableAt}.Stamp(key, e.SignedAt)
		if signed.Signature != e.Signature {
			t.Errorf("%q: %s", e.Queue, signed.Signature)
		}
		read, ok := ReadEnvelope(signed.Write())
		if !ok || read != signed || !read.Holds([]SigningKey{key}) {
			t.Errorf("read back %+v", read)
		}
	}
	if len(shared.Derivations) == 0 || len(shared.Envelopes) == 0 {
		t.Fatal("no vectors")
	}
}

func TestHMACIsTheKnownOne(t *testing.T) {
	if got := hmacHex([]byte("Jefe"), []byte("what do ya want for nothing?")); got != "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843" {
		t.Fatal(got)
	}
}

func signed(t *testing.T, environment string) (Envelope, SigningKey) {
	t.Helper()
	key, _ := DeriveSigningKey("base64:c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I=", environment)

	return Envelope{Payload: `{"id":"01","job":"app/jobs.Send","data":{}}`, Queue: "default"}.Stamp(key, unixNow()), key
}

func TestAJobRunsOnlyWithItsOwnFreshSignatureOnItsOwnQueue(t *testing.T) {
	job, key := signed(t, "production")
	other, _ := DeriveSigningKey("base64:c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I=", "test")
	old, _ := DeriveSigningKey("base64:b2xkLW9sZC1vbGQtb2xkLW9sZC1vbGQtb2xkLW9sZC0=", "production")
	now := unixNow()
	own := []string{"default"}

	tampered := job
	tampered.Attempts = 5
	unsigned := job
	unsigned.Signature = ""
	elsewhere := job
	elsewhere.Queue = "other"
	elsewhere = elsewhere.Stamp(key, now)

	cases := map[string]struct {
		envelope Envelope
		keys     []SigningKey
		moment   int64
		reason   string
	}{
		"its own":                    {job, []SigningKey{key}, now, ""},
		"after the key was replaced": {job, []SigningKey{old, key}, now, ""},
		"another environment":        {job, []SigningKey{other}, now, "its signature does not hold"},
		"changed":                    {tampered, []SigningKey{key}, now, "its signature does not hold"},
		"unsigned":                   {unsigned, []SigningKey{key}, now, "it carries no signature"},
		"kept for too long":          {job, []SigningKey{key}, now + MaxJobAge + 1, "it was signed too long ago"},
		"from the future":            {job, []SigningKey{key}, now - ClockSkew - 1, "it was signed too long ago"},
		"another queue":              {elsewhere, []SigningKey{key}, now, "it was put on a queue that is not this application's"},
	}
	for name, c := range cases {
		runs, reason := Judge(c.envelope, c.keys, own, c.moment, MaxJobAge)
		if runs != (c.reason == "") || reason != c.reason {
			t.Errorf("%s: %v %q", name, runs, reason)
		}
	}
}

func TestTheKeysComeFromTheApplicationKeyAndTheEnvironment(t *testing.T) {
	env := lookupOf(map[string]string{"APP_KEY": "current", "APP_PREVIOUS_KEYS": "one, ,two", "BREWLESS_ENVIRONMENT": "production"})
	keys := SigningKeysFromEnv(env)
	first, _ := DeriveSigningKey("current", "production")

	if len(keys) != 3 || keys[0] != first {
		t.Fatalf("%v", keys)
	}
	if SigningKeysFromEnv(lookupOf(map[string]string{"APP_PREVIOUS_KEYS": "one"})) != nil {
		t.Fatal("signed without an application key")
	}
	if strings.Contains(first.String(), first.key) {
		t.Fatal("the key is printed")
	}
}
