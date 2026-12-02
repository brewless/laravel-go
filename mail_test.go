package brewless

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.laravel.com/mail"
)

// fakeSMTP is a mail server without TLS that writes down what it was told.
type fakeSMTP struct {
	listener net.Listener
	mu       sync.Mutex
	lines    []string
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeSMTP{listener: listener}
	t.Cleanup(func() { _ = listener.Close() })

	go server.serve()

	return server
}

func (s *fakeSMTP) port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *fakeSMTP) said() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return strings.Join(s.lines, "\n")
}

func (s *fakeSMTP) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.talk(conn)
	}
}

func (s *fakeSMTP) talk(conn net.Conn) {
	defer conn.Close()

	reader := bufio.NewReader(conn)
	write := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	write("220 fake ESMTP")

	inData := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.mu.Lock()
		s.lines = append(s.lines, line)
		s.mu.Unlock()

		switch {
		case inData && line == ".":
			inData = false
			write("250 queued")
		case inData:
		case strings.HasPrefix(line, "EHLO"):
			// No STARTTLS, and AUTH offered, so a client that would sign in over
			// a plain connection could.
			write("250-fake")
			write("250 AUTH PLAIN")
		case strings.HasPrefix(line, "DATA"):
			inData = true
			write("354 go on")
		case strings.HasPrefix(line, "QUIT"):
			write("221 bye")

			return
		default:
			write("250 ok")
		}
	}
}

func email() *mail.Email {
	return &mail.Email{
		ID:      "01",
		From:    mail.Addr("app@example.com"),
		To:      []mail.Address{mail.Addr("to@example.com")},
		BCC:     []mail.Address{mail.Addr("hidden@example.com")},
		Subject: "Hello",
		Text:    "Hi there",
	}
}

func TestASignInIsNeverSentOverAPlainConnection(t *testing.T) {
	server := newFakeSMTP(t)
	transport := SMTPFromEnv(lookupOf(map[string]string{
		"MAIL_HOST": "127.0.0.1", "MAIL_PORT": strconv.Itoa(server.port()),
		"MAIL_USERNAME": "project", "MAIL_PASSWORD": "secret-key", "MAIL_SCHEME": "plain",
	}))

	err := transport.Send(context.Background(), email())

	if !errors.Is(err, ErrNoStartTLS) {
		t.Fatalf("sent anyway: %v", err)
	}
	if said := server.said(); strings.Contains(said, "AUTH") || strings.Contains(said, "MAIL FROM") {
		t.Fatalf("the server was told:\n%s", said)
	}
}

func TestWithoutASignInMailGoesToEveryRecipient(t *testing.T) {
	server := newFakeSMTP(t)
	transport := SMTPFromEnv(lookupOf(map[string]string{"MAIL_HOST": "127.0.0.1", "MAIL_PORT": strconv.Itoa(server.port())}))

	if err := transport.Send(context.Background(), email()); err != nil {
		t.Fatal(err)
	}

	said := server.said()
	for _, expected := range []string{"MAIL FROM:<app@example.com>", "RCPT TO:<to@example.com>", "RCPT TO:<hidden@example.com>", "Subject: Hello"} {
		if !strings.Contains(said, expected) {
			t.Errorf("no %q in:\n%s", expected, said)
		}
	}
	if strings.Contains(said, "Bcc:") {
		t.Errorf("the blind copy shows in the message:\n%s", said)
	}
}

func TestTheEncryptionFollowsTheSchemeThePortAndTheSignIn(t *testing.T) {
	cases := []struct {
		env      map[string]string
		expected Encryption
	}{
		{map[string]string{"MAIL_HOST": "smtp.tem.scaleway.com", "MAIL_PORT": "587", "MAIL_USERNAME": "p", "MAIL_PASSWORD": "k"}, StartTLS},
		{map[string]string{"MAIL_PORT": "465", "MAIL_USERNAME": "p"}, ImplicitTLS},
		{map[string]string{"MAIL_SCHEME": "smtps"}, ImplicitTLS},
		// A sign-in overrules plain.
		{map[string]string{"MAIL_SCHEME": "plain", "MAIL_PASSWORD": "k"}, StartTLS},
		{map[string]string{"MAIL_SCHEME": "plain", "MAIL_PORT": "1025"}, Plain},
		{map[string]string{"MAIL_PORT": "1025"}, WhenOffered},
	}
	for _, c := range cases {
		if got := SMTPFromEnv(lookupOf(c.env)).Encryption; got != c.expected {
			t.Errorf("%v: %v", c.env, got)
		}
	}
	if transport := SMTPFromEnv(lookupOf(map[string]string{"MAIL_PORT": "nope"})); transport.Port != 587 || transport.Host != "127.0.0.1" {
		t.Errorf("%+v", transport)
	}
}

func lookupOf(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, set := env[key]

		return value, set
	}
}
