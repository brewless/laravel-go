package brewless

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/mail"
)

// MailerName is the mailer the package adds: MAIL_MAILER=smtp.
//
// The framework sends mail through Resend, Amazon SES or its log. Brewless
// gives an application with Scaleway Transactional Email the variables a
// Laravel PHP application reads: MAIL_MAILER=smtp,
// MAIL_HOST=smtp.tem.scaleway.com, MAIL_PORT=587, MAIL_USERNAME (the project)
// and MAIL_PASSWORD (a secret key). The package adds a mailer named smtp that
// reads exactly those, so they work unchanged.
const MailerName = "smtp"

// Encryption says how the connection to the mail server is encrypted.
type Encryption int

const (
	// StartTLS upgrades a plain connection, or no mail is sent (port 587).
	StartTLS Encryption = iota
	// ImplicitTLS speaks TLS from the first byte (port 465, MAIL_SCHEME=smtps).
	ImplicitTLS
	// WhenOffered takes STARTTLS when the server offers it. Only for a mailer
	// without a sign-in, such as a mail catcher on a developer's machine.
	WhenOffered
	// Plain never encrypts (MAIL_SCHEME=plain). Only without a sign-in.
	Plain
)

// SMTP is a mail.Transport that hands mail to an SMTP server. A sign-in is
// never sent over a connection that is not encrypted.
type SMTP struct {
	Host       string
	Port       int
	Username   string
	Password   string
	Encryption Encryption
	// LocalName is what the transport calls itself in EHLO; localhost when
	// empty.
	LocalName string
	// Timeout bounds the whole conversation; 30 seconds when zero.
	Timeout time.Duration
	// TLS is the TLS configuration; one that checks the server's certificate
	// against Host when nil.
	TLS *tls.Config
}

// SMTPFromEnv reads the transport from the variables a Laravel PHP
// application reads: MAIL_HOST, MAIL_PORT, MAIL_USERNAME, MAIL_PASSWORD,
// MAIL_SCHEME (smtps, smtp or plain) and MAIL_EHLO_DOMAIN.
func SMTPFromEnv(lookup func(string) (string, bool)) *SMTP {
	text := func(key string) string {
		value, _ := lookup(key)

		return strings.TrimSpace(value)
	}

	port, err := strconv.Atoi(text("MAIL_PORT"))
	if err != nil || port <= 0 || port > 65535 {
		port = 587
	}

	transport := &SMTP{
		Host:      cmp.Or(text("MAIL_HOST"), "127.0.0.1"),
		Port:      port,
		Username:  text("MAIL_USERNAME"),
		Password:  text("MAIL_PASSWORD"),
		LocalName: text("MAIL_EHLO_DOMAIN"),
	}
	transport.Encryption = encryptionFor(strings.ToLower(text("MAIL_SCHEME")), port, transport.signsIn())

	return transport
}

// encryptionFor picks the encryption from the scheme and the port. With a
// sign-in it is always TLS or STARTTLS.
func encryptionFor(scheme string, port int, signsIn bool) Encryption {
	switch {
	case scheme == "smtps" || port == 465:
		return ImplicitTLS
	case signsIn:
		return StartTLS
	case scheme == "plain":
		return Plain
	default:
		return WhenOffered
	}
}

func (t *SMTP) signsIn() bool {
	return t.Username != "" || t.Password != ""
}

// ErrNoStartTLS is returned when a server that has to take STARTTLS does not
// offer it: the mail is not sent, and no sign-in is sent either.
var ErrNoStartTLS = errors.New("brewless: the mail server does not offer STARTTLS, so no mail was sent over a plain connection")

// Send implements mail.Transport.
func (t *SMTP) Send(ctx context.Context, email *mail.Email) error {
	message, err := email.MIME(ctx)
	if err != nil {
		return err
	}

	recipients := make([]string, 0, len(email.To)+len(email.CC)+len(email.BCC))
	for _, list := range [][]mail.Address{email.To, email.CC, email.BCC} {
		for _, address := range list {
			recipients = append(recipients, address.Email)
		}
	}
	if len(recipients) == 0 {
		return errors.New("brewless: the email has no recipient")
	}

	ctx, cancel := context.WithTimeout(ctx, cmp.Or(t.Timeout, 30*time.Second))
	defer cancel()

	client, err := t.dial(ctx)
	if err != nil {
		return err
	}
	defer client.Close()

	if err := t.secure(client); err != nil {
		return err
	}

	if t.signsIn() {
		// net/smtp refuses PLAIN over a connection that is not TLS, a second
		// guard behind secure.
		if err := client.Auth(smtp.PlainAuth("", t.Username, t.Password, t.Host)); err != nil {
			return fmt.Errorf("brewless: the mail server refused the sign-in: %w", err)
		}
	}

	if err := client.Mail(email.From.Email); err != nil {
		return err
	}
	for _, recipient := range recipients {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}

	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(message); err != nil {
		_ = writer.Close()

		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}

	return client.Quit()
}

func (t *SMTP) tlsConfig() *tls.Config {
	if t.TLS != nil {
		return t.TLS.Clone()
	}

	return &tls.Config{ServerName: t.Host, MinVersion: tls.VersionTLS12}
}

func (t *SMTP) dial(ctx context.Context) (*smtp.Client, error) {
	address := net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	dialer := &net.Dialer{}

	var (
		conn net.Conn
		err  error
	)
	if t.Encryption == ImplicitTLS {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: t.tlsConfig()}).DialContext(ctx, "tcp", address)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	client, err := smtp.NewClient(conn, t.Host)
	if err != nil {
		_ = conn.Close()

		return nil, err
	}
	if err := client.Hello(cmp.Or(t.LocalName, "localhost")); err != nil {
		_ = client.Close()

		return nil, err
	}

	return client, nil
}

// secure upgrades the connection where it has to be, and refuses to go on
// over a plain one where a sign-in would follow.
func (t *SMTP) secure(client *smtp.Client) error {
	switch t.Encryption {
	case ImplicitTLS, Plain:
		return nil
	}

	offered, _ := client.Extension("STARTTLS")
	if !offered {
		if t.Encryption == StartTLS || t.signsIn() {
			return ErrNoStartTLS
		}

		return nil
	}

	return client.StartTLS(t.tlsConfig())
}
