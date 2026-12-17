package builtins

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/pkg/runner"
)

// EmailName is the registry name of the SMTP notification runner.
const EmailName = "email"

// emailAuthEnv names where the SMTP password comes from. The config file
// never carries it, matching the repo-wide rule that secrets live in the
// environment.
const emailAuthEnv = "CAIRNOS_RUNNER_EMAIL_PASSWORD"

// Email config keys and defaults.
const (
	cfgKeyHost = "host"
	cfgKeyPort = "port"
	cfgKeyFrom = "from"
	cfgKeyUser = "user"

	defaultSMTPPort = "587"
)

// Email params.
const (
	paramTo      = "to"
	paramSubject = "subject"
	paramBody    = "body"
)

// Stable machine codes the SMTP conversation reuses.
const (
	codeEmailAddress = EmailName + ".address"
	codeEmailSend    = EmailName + ".send"

	// smtpTransientMin and smtpPermanentMin bound the 4yz replies, which SMTP
	// (RFC 5321) defines as a refusal a later attempt may clear.
	smtpTransientMin = 400
	smtpPermanentMin = 500
)

// crlf is the line terminator RFC 5322 message headers require.
const crlf = "\r\n"

// headerOverhead is the Grow headroom for the fixed header labels and CRLF
// separators around the variable message parts.
const headerOverhead = 64

// smtpReplyGrace is how long a caller's stop that comes once the body is on the
// wire waits before closing the connection. It is long enough to send the end
// marker and read a reply the server already sent, and a stop is never held
// longer than that.
const smtpReplyGrace = 2 * time.Second

// Email sends a notification message over SMTP, one of the terminal-action
// sinks in the built-ins table.
//
// Config: host, port (default 587), from, and an optional auth user; the
// password comes from the CAIRNOS_RUNNER_EMAIL_PASSWORD environment variable
// at send time. Params: to, body, and an optional subject. STARTTLS engages
// whenever the server advertises it, mirroring smtp.SendMail's default.
type Email struct {
	// env answers the password variable at send time, injected so a test can
	// supply one without setting it for the whole process.
	env environ.Lookup

	host string
	port string
	from string
	user string
}

// NewEmail builds the runner from its config block. An empty block still
// builds (the registry constructs every built-in at startup); Validate
// reports the missing settings when a workflow actually references the
// runner.
func NewEmail(cfg map[string]any, lookup environ.Lookup) (*Email, error) {
	host, err := configValue(cfg, cfgKeyHost, "")
	if err != nil {
		return nil, err
	}

	port, err := configPortText(cfg)
	if err != nil {
		return nil, err
	}

	from, err := configValue(cfg, cfgKeyFrom, "")
	if err != nil {
		return nil, err
	}

	user, err := configValue(cfg, cfgKeyUser, "")
	if err != nil {
		return nil, err
	}

	return &Email{host: host, port: port, from: from, user: user, env: lookup}, nil
}

// EmailFactory adapts NewEmail to the registry contract.
func EmailFactory(lookup environ.Lookup) runner.Factory {
	return asFactory(func(cfg map[string]any) (*Email, error) {
		return NewEmail(cfg, lookup)
	})
}

// Name implements runner.Runner.
func (*Email) Name() string {
	return EmailName
}

// Validate implements runner.Runner: the runner must be configured, and
// params must carry string to and body values (subject optional).
func (e *Email) Validate(task *runner.Task) error {
	if e.host == "" || e.from == "" {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: EmailName + ".not_configured",
			Message: "runner config must set host and from",
		}
	}

	if err := requireStringParam(task, paramTo, EmailName); err != nil {
		return err
	}

	if err := requireStringParam(task, paramBody, EmailName); err != nil {
		return err
	}

	return optionalStringParam(task, paramSubject, EmailName)
}

// Execute implements runner.Runner.
func (e *Email) Execute(ctx context.Context, task *runner.Task) (runner.Result, error) {
	if err := e.Validate(task); err != nil {
		return runner.Result{}, err
	}

	recipient, _ := task.Params[paramTo].(string)
	body, _ := task.Params[paramBody].(string)
	subject, _ := task.Params[paramSubject].(string)

	// Line breaks in header values would let a workflow param smuggle extra
	// headers (Bcc, a second To) into the message.
	if strings.ContainsAny(recipient+subject, crlf) {
		return runner.Result{}, &runner.Error{
			Class: runner.ClassPermanent, Code: EmailName + ".bad_params",
			Message: "to and subject must not contain line breaks",
		}
	}

	start := time.Now()

	if err := e.send(ctx, recipient, subject, body); err != nil {
		return runner.Result{}, err
	}

	return runner.Result{
		Output: "sent",
		Usage:  runner.Usage{Latency: time.Since(start)},
		Meta:   map[string]string{paramTo: recipient},
	}, nil
}

// send drives one SMTP conversation. Dial and handshake failures are
// transient (the server may come back); auth and addressing rejections are
// permanent because retrying resends the same bad credentials or address.
func (e *Email) send(ctx context.Context, recipient, subject, body string) error {
	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(e.host, e.port))
	if err != nil {
		// A dial the caller's cancel or deadline cut short says nothing about
		// the server, so it comes back unclassified.
		if ctx.Err() != nil {
			return fmt.Errorf("dial %s: %w", e.host, ctx.Err())
		}

		return &runner.Error{
			Class: runner.ClassTransient, Code: EmailName + ".dial",
			Message: "dial " + e.host + ": " + err.Error(), Cause: err,
		}
	}

	// net/smtp takes no context, so closing the connection when the caller's
	// context ends is what unblocks a stalled exchange. The watch stops before
	// the end of the message goes out, and finishMessage takes over from there.
	stopWatching := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatching()

	client, err := smtp.NewClient(conn, e.host)
	if err != nil {
		// Closing the raw conn directly: the client never took ownership.
		_ = conn.Close()

		if ctx.Err() != nil {
			return fmt.Errorf("smtp greeting: %w", ctx.Err())
		}

		return &runner.Error{
			Class: runner.ClassTransient, Code: EmailName + ".greeting",
			Message: "smtp greeting: " + err.Error(), Cause: err,
		}
	}

	// Quit below ends the session; this close only matters on early error
	// returns, and closing a finished session twice is harmless.
	defer func() { _ = client.Close() }()

	if err := e.handshake(client); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("smtp handshake: %w", ctx.Err())
		}

		return err
	}

	writer, submitErr := submitMessage(client, mailMessage{from: e.from, to: recipient, subject: subject, body: body})
	if submitErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("submit message: %w", ctx.Err())
		}

		return submitErr
	}

	// The message has no end yet, so a stop that already came still aborts it.
	stopWatching()

	if ctx.Err() != nil {
		return fmt.Errorf("submit message: %w", ctx.Err())
	}

	if err := finishMessage(ctx, conn, writer); err != nil {
		return err
	}

	// Delivery is settled, so a stop cuts the QUIT at once again.
	stopQuitWatch := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopQuitWatch()

	// A failed QUIT after the server accepted the message is not a delivery
	// failure, so it is only logged.
	if err := client.Quit(); err != nil {
		slog.WarnContext(ctx, "smtp quit after delivery", logKeyHost, e.host, logKeyError, err)
	}

	return nil
}

// handshake upgrades to TLS when offered and authenticates when a user is
// configured.
func (e *Email) handshake(client *smtp.Client) error {
	if hasTLS, _ := client.Extension("STARTTLS"); hasTLS {
		tlsCfg := &tls.Config{ServerName: e.host, MinVersion: tls.VersionTLS12}

		if err := client.StartTLS(tlsCfg); err != nil {
			return &runner.Error{
				Class: runner.ClassTransient, Code: EmailName + ".tls",
				Message: "starttls: " + err.Error(), Cause: err,
			}
		}
	}

	if e.user == "" {
		return nil
	}

	auth := smtp.PlainAuth("", e.user, e.env.Get(emailAuthEnv), e.host)

	if err := client.Auth(auth); err != nil {
		return &runner.Error{
			Class: runner.ClassPermanent, Code: EmailName + ".auth",
			Message: "authenticate as " + e.user + ": " + err.Error(), Cause: err,
		}
	}

	return nil
}

// mailMessage is the one message a send delivers. Execute already rejected
// line breaks in the header values.
type mailMessage struct {
	from    string
	to      string
	subject string
	body    string
}

// submitMessage runs the MAIL/RCPT/DATA sequence and writes the body, and the
// returned writer's Close sends its end. A refusing reply is transient when it
// is a 4yz, since the server asks for a later try, and permanent otherwise. A
// step that fails with no reply is transient, because the connection, not the
// message, failed.
func submitMessage(client *smtp.Client, msg mailMessage) (io.WriteCloser, error) {
	if err := client.Mail(msg.from); err != nil {
		if class, replied := smtpReplyClass(err); replied {
			return nil, &runner.Error{
				Class: class, Code: codeEmailAddress,
				Message: "sender rejected: " + err.Error(), Cause: err,
			}
		}

		return nil, &runner.Error{
			Class: runner.ClassTransient, Code: codeEmailSend,
			Message: "send MAIL command: " + err.Error(), Cause: err,
		}
	}

	if err := client.Rcpt(msg.to); err != nil {
		if class, replied := smtpReplyClass(err); replied {
			return nil, &runner.Error{
				Class: class, Code: codeEmailAddress,
				Message: "recipient rejected: " + err.Error(), Cause: err,
			}
		}

		return nil, &runner.Error{
			Class: runner.ClassTransient, Code: codeEmailSend,
			Message: "send RCPT command: " + err.Error(), Cause: err,
		}
	}

	writer, err := client.Data()
	if err != nil {
		class, _ := smtpReplyClass(err)

		return nil, &runner.Error{
			Class: class, Code: codeEmailSend,
			Message: "open data: " + err.Error(), Cause: err,
		}
	}

	// The data writer buffers a small body until Close. Flushing it here puts
	// the body on the wire while a stop still aborts it, so the grace covers
	// only the end marker.
	_, err = writer.Write(msg.compose())
	if err == nil {
		err = client.Text.W.Flush()
	}

	if err != nil {
		_ = writer.Close()

		return nil, &runner.Error{
			Class: runner.ClassTransient, Code: codeEmailSend,
			Message: "write message: " + err.Error(), Cause: err,
		}
	}

	return writer, nil
}

// finishMessage sends the end of the message and reads the server's verdict.
// The server may accept the message once the end arrives, so a stop from here
// on gives the reply smtpReplyGrace to arrive. A reply that arrives is the
// result whatever the context says, and a stop with no reply stays the
// unclassified caller stop.
func finishMessage(ctx context.Context, conn net.Conn, writer io.WriteCloser) error {
	stopGrace := context.AfterFunc(ctx, func() {
		// SetDeadline on a TCP connection fails only once it is closed, and a
		// second close changes nothing. The close is there because errcheck
		// does not allow the error to be dropped.
		if err := conn.SetDeadline(time.Now().Add(smtpReplyGrace)); err != nil {
			_ = conn.Close()
		}
	})
	defer stopGrace()

	err := writer.Close()
	if err == nil {
		return nil
	}

	class, replied := smtpReplyClass(err)
	if !replied && ctx.Err() != nil {
		return fmt.Errorf("submit message: %w", ctx.Err())
	}

	return &runner.Error{
		Class: class, Code: codeEmailSend,
		Message: "finish message: " + err.Error(), Cause: err,
	}
}

// smtpReplyClass reports whether err carries an SMTP reply, and the class the
// failure calls for: transient for a 4yz reply or for no reply at all, which
// means the connection failed, and permanent for any other reply.
func smtpReplyClass(err error) (runner.ErrorClass, bool) {
	reply, replied := errors.AsType[*textproto.Error](err)
	if !replied {
		return runner.ClassTransient, false
	}

	if reply.Code >= smtpTransientMin && reply.Code < smtpPermanentMin {
		return runner.ClassTransient, true
	}

	return runner.ClassPermanent, true
}

// compose assembles a minimal RFC 5322 message.
func (m mailMessage) compose() []byte {
	var msg strings.Builder

	msg.Grow(len(m.from) + len(m.to) + len(m.subject) + len(m.body) + headerOverhead)

	msg.WriteString("From: ")
	msg.WriteString(m.from)
	msg.WriteString(crlf)
	msg.WriteString("To: ")
	msg.WriteString(m.to)
	msg.WriteString(crlf)

	if m.subject != "" {
		msg.WriteString("Subject: ")
		msg.WriteString(m.subject)
		msg.WriteString(crlf)
	}

	msg.WriteString(crlf)
	msg.WriteString(m.body)
	msg.WriteString(crlf)

	return []byte(msg.String())
}

// configPortText reads the port config key, accepting the TOML integer form
// and the string form so both port = 587 and port = "587" work.
func configPortText(cfg map[string]any) (string, error) {
	raw, exists := cfg[cfgKeyPort]
	if !exists {
		return defaultSMTPPort, nil
	}

	switch value := raw.(type) {
	case int64:
		return strconv.FormatInt(value, 10), nil
	case string:
		return value, nil
	default:
		return "", fmt.Errorf("%w: %s must be an integer or string", ErrConfigValue, cfgKeyPort)
	}
}
