// Package mail sends the few emails the backend needs.
package mail

import (
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// Sender delivers a plain-text message.
type Sender interface {
	Send(to, subject, body string) error
}

// Log prints messages instead of sending them, for development.
type Log struct{}

// Send implements Sender.
func (Log) Send(to, subject, body string) error {
	slog.Info("email (non inviata, SMTP non configurato)", "to", to, "subject", subject, "body", body)
	return nil
}

// SMTP server with STARTTLS.
type SMTP struct{ Addr, User, Password, From string }

// Send implements Sender.
func (s SMTP) Send(to, subject, body string) error {
	if strings.ContainsAny(to+s.From, "\r\n") {
		return fmt.Errorf("mail: bad address")
	}
	host, _, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return err
	}
	var auth smtp.Auth
	if s.User != "" {
		auth = smtp.PlainAuth("", s.User, s.Password, host)
	}
	msg := fmt.Sprintf("From: Botless <%s>\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n",
		s.From, to, mime.QEncoding.Encode("utf-8", strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)), time.Now().Format(time.RFC1123Z), strings.ReplaceAll(body, "\n", "\r\n"))
	return smtp.SendMail(s.Addr, auth, s.From, []string{to}, []byte(msg))
}
