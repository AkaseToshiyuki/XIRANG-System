package mailnotify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
)

func sendSMTP(ctx context.Context, c domain.MailSettings, password string, m domain.MailDelivery) error {
	return deliverSMTP(ctx, c, password, m, nil)
}

// A plaintext SMTP greeting seen during the very first TLS handshake is a
// positive signal that the same endpoint expects an SMTP STARTTLS upgrade.
var errSMTPGreeting = errors.New("SMTP greeting on implicit TLS connection")

func deliverSMTP(ctx context.Context, c domain.MailSettings, password string, m domain.MailDelivery, roots *x509.CertPool) error {
	if !c.Enabled || c.Host == "" || c.From == "" || (c.TLSMode != "tls" && c.TLSMode != "starttls") {
		return &domain.MailFailure{Stage: "configuration"}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := deliverSMTPMode(ctx, c, password, m, roots)
	if err == errSMTPGreeting {
		// Nothing beyond ClientHello has been sent. Use a fresh connection;
		// both paths require a verified TLS session before any envelope or AUTH.
		c.TLSMode = "starttls"
		return deliverSMTPMode(ctx, c, password, m, roots)
	}
	return err
}

// Keep only the operation and numeric SMTP reply. Relays frequently echo
// private recipients, usernames and message contents in the response text.
func smtpFailure(stage string, err error) *domain.MailFailure {
	f := &domain.MailFailure{Stage: stage}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var reply *textproto.Error
	switch {
	case errors.As(err, &dns):
		f.Stage = "dns"
	case errors.As(err, &cert):
		f.Stage = "certificate"
	case errors.As(err, &reply) && reply.Code >= 400 && reply.Code <= 599:
		f.SMTPCode = reply.Code
	}
	return f
}

func deliverSMTPMode(ctx context.Context, c domain.MailSettings, password string, m domain.MailDelivery, roots *x509.CertPool) error {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return smtpFailure("connect", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return smtpFailure("connect", err)
	}
	config := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12, RootCAs: roots}
	var transport net.Conn = conn
	if c.TLSMode == "tls" {
		secure := tls.Client(conn, config)
		if err = secure.HandshakeContext(ctx); err != nil {
			var header tls.RecordHeaderError
			if errors.As(err, &header) && header.Conn != nil && (string(header.RecordHeader[:4]) == "220 " || string(header.RecordHeader[:4]) == "220-") {
				return errSMTPGreeting
			}
			return smtpFailure("tls", err)
		}
		transport = secure
	}
	client, err := smtp.NewClient(transport, c.Host)
	if err != nil {
		return smtpFailure("greeting", err)
	}
	defer client.Close()
	if c.TLSMode == "starttls" {
		if supported, _ := client.Extension("STARTTLS"); !supported {
			return &domain.MailFailure{Stage: "starttls"}
		}
		if err = client.StartTLS(config); err != nil {
			return smtpFailure("tls", err)
		}
	}
	if c.Username != "" {
		if err = client.Auth(smtp.PlainAuth("", c.Username, password, c.Host)); err != nil {
			return smtpFailure("auth", err)
		}
	}
	if err = client.Mail(c.From); err != nil {
		return smtpFailure("sender", err)
	}
	if err = client.Rcpt(m.Address); err != nil {
		return smtpFailure("recipient", err)
	}
	w, err := client.Data()
	if err != nil {
		return smtpFailure("data", err)
	}
	subject := strings.NewReplacer("\r", " ", "\n", " ").Replace(m.Title)
	_, err = fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@xirang.local>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n", c.From, m.Address, mime.QEncoding.Encode("UTF-8", subject), m.Created.UTC().Format(time.RFC1123Z), m.ID)
	if err != nil {
		return smtpFailure("data", err)
	}
	data := base64.StdEncoding.EncodeToString([]byte(m.Message))
	for len(data) > 0 {
		n := min(76, len(data))
		if _, err = fmt.Fprintf(w, "%s\r\n", data[:n]); err != nil {
			return smtpFailure("data", err)
		}
		data = data[n:]
	}
	// The DATA result is the relay's acceptance; QUIT may fail after acceptance.
	if err = w.Close(); err != nil {
		return smtpFailure("data", err)
	}
	return nil
}
