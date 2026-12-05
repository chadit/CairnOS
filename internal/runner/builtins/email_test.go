package builtins_test

import (
	"bufio"
	"errors"
	"io"
	"maps"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/pkg/runner"
)

const (
	hostKey    = "host"
	portKey    = "port"
	fromKey    = "from"
	toKey      = "to"
	subjectKey = "subject"

	testSMTPHost  = "smtp.cairn.test"
	testRecipient = "dev@cairn.test"
	testSender    = "cairn@cairn.test"
	testBody      = "hi"

	// loopbackHost is the SMTP host the dial cases aim at, paired with
	// refusedPort so nothing answers.
	loopbackHost = "127.0.0.1"

	// emailUserKey turns on the SMTP login.
	emailUserKey = "user"

	// actionNotify is the fixture action name the notification tests share.
	actionNotify = "notify"
)

func emailTask(params map[string]any) *runner.Task {
	return &runner.Task{RunID: testRunID, ActionName: actionNotify, Params: params, Resolved: true}
}

func TestEmailValidate(t *testing.T) {
	t.Parallel()

	configured := map[string]any{hostKey: testSMTPHost, fromKey: testSender}

	cases := []struct {
		cfg     map[string]any
		params  map[string]any
		name    string
		wantErr bool
	}{
		{name: "unconfigured runner", params: map[string]any{toKey: testRecipient, bodyKey: testBody}, wantErr: true},
		{name: caseMissingTo, cfg: configured, params: map[string]any{bodyKey: testBody}, wantErr: true},
		{name: caseMissingBody, cfg: configured, params: map[string]any{toKey: testRecipient}, wantErr: true},
		{name: "non-string subject", cfg: configured, params: map[string]any{toKey: testRecipient, bodyKey: testBody, subjectKey: int64(1)}, wantErr: true},
		{name: "complete params", cfg: configured, params: map[string]any{toKey: testRecipient, bodyKey: testBody, subjectKey: "ping"}, wantErr: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mail, err := builtins.NewEmail(tt.cfg, environ.Map(nil))
			if err != nil {
				t.Fatalf("new email: %v", err)
			}

			err = mail.Validate(emailTask(tt.params))

			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("validate error = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

// refusedPort needs root to bind, which is what makes a dial to it fail.
const refusedPort = 1

func TestEmailDialFailureIsTransient(t *testing.T) {
	t.Parallel()

	// Port 1 needs root to bind, so nothing in this suite can answer there and
	// the dial is refused every run. Taking an ephemeral port and closing it
	// races instead: another test's listener can pick the same port up and
	// answer the dial this case needs refused.
	cfg := map[string]any{
		hostKey: loopbackHost,
		portKey: int64(refusedPort),
		fromKey: testSender,
	}

	mail, err := builtins.NewEmail(cfg, environ.Map(nil))
	if err != nil {
		t.Fatalf("new email: %v", err)
	}

	_, err = mail.Execute(t.Context(), emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified || classified.Class != runner.ClassTransient || classified.Code != "email.dial" {
		t.Fatalf("error = %v, want transient email.dial", err)
	}
}

func TestEmailRejectsHeaderInjection(t *testing.T) {
	t.Parallel()

	cfg := map[string]any{hostKey: testSMTPHost, fromKey: testSender}

	mail, err := builtins.NewEmail(cfg, environ.Map(nil))
	if err != nil {
		t.Fatalf("new email: %v", err)
	}

	params := map[string]any{
		toKey:   testRecipient + "\r\nBcc: hidden@evil.test",
		bodyKey: testBody,
	}

	_, err = mail.Execute(t.Context(), emailTask(params))

	classified, isClassified := errors.AsType[*runner.Error](err)
	if !isClassified || classified.Class != runner.ClassPermanent || classified.Code != "email.bad_params" {
		t.Fatalf("error = %v, want permanent email.bad_params", err)
	}
}

// TestEmailDialTheCallerEndedIsUnclassified covers a dial under a context the
// caller already ended. The cut-short dial says nothing about the server, so
// the run comes back unclassified with the context's error kept, not as a
// transient email.dial. The dial never starts, so no mail can go out.
func TestEmailDialTheCallerEndedIsUnclassified(t *testing.T) {
	t.Parallel()

	cfg := map[string]any{hostKey: loopbackHost, portKey: int64(refusedPort), fromKey: testSender}

	for _, tt := range stopCases() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mail, err := builtins.NewEmail(cfg, environ.Map(nil))
			if err != nil {
				t.Fatalf("new email: %v", err)
			}

			ended := &handEnded{done: make(chan struct{}), err: tt.cause}
			close(ended.done)

			_, err = mail.Execute(ended, emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))

			requireCallerStop(t, err, tt.cause)
		})
	}
}

// The lines the fixture SMTP server watches for: its own greeting, the
// client's EHLO, MAIL, RCPT and DATA commands, and the line that ends a
// message body.
const (
	smtpAtGreeting = "greeting"
	smtpAtHello    = "EHLO"
	smtpAtMail     = "MAIL"
	smtpAtRcpt     = "RCPT"
	smtpAtData     = "DATA"
	smtpAtDataEnd  = "."
)

// smtpAction is what the fixture server does at the line it watches for.
type smtpAction int

const (
	// smtpStallThere reports and leaves the client unanswered until the test
	// ends.
	smtpStallThere smtpAction = iota

	// smtpDropThere closes the connection without a reply.
	smtpDropThere

	// smtpRefuseThere answers with the script's reply and keeps serving.
	smtpRefuseThere

	// smtpAnswerLater reports, waits until the script's answer channel closes
	// and then for the script's delay, then answers with the script's reply and
	// keeps serving. A case ends its caller's context in that gap.
	smtpAnswerLater
)

// scriptedSMTP serves one SMTP conversation on a loopback listener the test
// owns. It answers like a server with no extensions until the line script.at
// names, then does what script.action says. The returned channel reports a
// stall. It returns the port to aim the runner at.
func scriptedSMTP(t *testing.T, script smtpScript) (int64, <-chan struct{}) {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", net.JoinHostPort(loopbackHost, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	addr, isTCP := listener.Addr().(*net.TCPAddr)
	if !isTCP {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	stalled := make(chan struct{}, oneShotBufferSize)
	release := make(chan struct{})
	served := make(chan struct{})
	script.stalled, script.release = stalled, release

	go func() {
		defer close(served)

		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}

		defer func() { _ = conn.Close() }()

		script.serve(conn)
	}()

	t.Cleanup(func() {
		close(release)

		_ = listener.Close()

		<-served
	})

	return int64(addr.Port), stalled
}

// smtpScript is the line the fixture server watches for, what it does there,
// the reply a refusal or late answer sends, the channel a stall reports on, the
// one the cleanup closes to let the server go, the one a case closes to let a
// late answer go, and that answer's delay. scriptedSMTP fills in stalled and
// release.
type smtpScript struct {
	stalled chan<- struct{}
	release <-chan struct{}
	answer  <-chan struct{}
	at      string
	reply   string
	delay   time.Duration
	action  smtpAction
}

// serve runs the server side of one conversation.
func (s smtpScript) serve(conn net.Conn) {
	greeting, keepServing := "220 fixture ESMTP\r\n", true
	if s.at == smtpAtGreeting {
		greeting, keepServing = s.act()
	}

	if !keepServing {
		return
	}

	if _, err := io.WriteString(conn, greeting); err != nil {
		return
	}

	reader := bufio.NewReader(conn)

	var inData bool

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}

		command := strings.TrimRight(line, "\r\n")

		// keepServing is still true here: the loop returns when it turns false.
		reply, nextInData := smtpReply(command, inData)
		if inData == (s.at == smtpAtDataEnd) && strings.HasPrefix(command+" ", s.at+" ") {
			reply, keepServing = s.act()
		}

		if !keepServing {
			return
		}

		inData = nextInData

		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

// act carries out the action at the watched line. It returns the reply to
// send, if any, and whether to keep serving.
func (s smtpScript) act() (string, bool) {
	switch s.action {
	case smtpRefuseThere:
		return s.reply + "\r\n", true
	case smtpAnswerLater:
		signalArrival(s.stalled)

		return s.answerLater()
	case smtpStallThere:
		signalArrival(s.stalled)
		<-s.release
	case smtpDropThere:
		// Returning without a reply is what drops the connection.
	}

	return "", false
}

// answerLater waits until the case closes answer, then for the script's delay,
// and returns the reply. It gives up when the cleanup releases the server.
func (s smtpScript) answerLater() (string, bool) {
	select {
	case <-s.answer:
	case <-s.release:
		return "", false
	}

	select {
	case <-time.After(s.delay):
		return s.reply + "\r\n", true
	case <-s.release:
		return "", false
	}
}

// smtpReply is the fixture server's answer to one line, and whether the next
// line is part of a message body. A body line gets no answer.
func smtpReply(command string, inData bool) (string, bool) {
	switch {
	case inData && command == smtpAtDataEnd:
		return "250 queued\r\n", false
	case inData:
		return "", true
	case strings.HasPrefix(command, smtpAtData):
		return "354 end with a dot\r\n", true
	case strings.HasPrefix(command, "QUIT"):
		return "221 bye\r\n", false
	default:
		return "250 ok\r\n", false
	}
}

// TestEmailCallerStopEndsAStalledConversation ends the caller's context while
// the SMTP server stalls before its greeting, at EHLO during the login, or
// after the message body. net/smtp takes no context, so the runner closes the
// connection when the context ends, after the reply grace in the last case:
// Execute comes back promptly, unclassified, with the context's error kept.
func TestEmailCallerStopEndsAStalledConversation(t *testing.T) {
	t.Parallel()

	// The EHLO row logs in, because net/smtp hides a failed EHLO from the
	// STARTTLS probe and the login is the handshake step that reports it.
	stalls := []struct {
		cfg  map[string]any
		name string
		at   string
	}{
		{name: "stall before the greeting", at: smtpAtGreeting},
		{name: "stall after the greeting", at: smtpAtHello, cfg: map[string]any{emailUserKey: testSender}},
		{name: "stall in DATA", at: smtpAtDataEnd},
	}

	for _, stall := range stalls {
		for _, stop := range stopCases() {
			t.Run(stall.name+"/"+stop.name, func(t *testing.T) {
				t.Parallel()

				port, stalled := scriptedSMTP(t, smtpScript{at: stall.at, action: smtpStallThere})

				cfg := map[string]any{hostKey: loopbackHost, portKey: port, fromKey: testSender}
				maps.Copy(cfg, stall.cfg)

				mail, err := builtins.NewEmail(cfg, environ.Map(nil))
				if err != nil {
					t.Fatalf("new email: %v", err)
				}

				ended := &handEnded{done: make(chan struct{}), err: stop.cause}
				done := make(chan error, oneShotBufferSize)

				go func() {
					_, execErr := mail.Execute(ended, emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))
					done <- execErr
				}()

				select {
				case <-stalled:
				case execErr := <-done:
					t.Fatalf("execute ended before the server stalled: %v", execErr)
				}

				close(ended.done)

				select {
				case execErr := <-done:
					requireCallerStop(t, execErr, stop.cause)
				case <-time.After(promptStop):
					t.Fatalf("execute still waiting on the stalled server %v after its caller ended it", promptStop)
				}
			})
		}
	}
}

// TestEmailAddressingFailureKeepsReplyAndConnectionApart covers the MAIL and
// RCPT steps. A 550 refuses the address for good, so it is a permanent
// email.address, and a 451 or 452 asks for a later try, so it is a transient
// one, each with the reply in its chain. A dropped connection gave no reply, so
// it is the transient email.send.
func TestEmailAddressingFailureKeepsReplyAndConnectionApart(t *testing.T) {
	t.Parallel()

	// The reply codes the refusal rows expect back in the chain, and the 550
	// line both 550 rows send.
	const (
		mailboxUnavailable = 550
		greylisted         = 451
		tooManyRecipients  = 452
		reply550           = "550 mailbox unavailable"
	)

	cases := []struct {
		name      string
		at        string
		reply     string
		wantCode  string
		action    smtpAction
		wantClass runner.ErrorClass
		wantReply int
	}{
		{name: "drop at MAIL", at: smtpAtMail, action: smtpDropThere, wantClass: runner.ClassTransient, wantCode: builtins.EmailName + ".send"},
		{name: "drop at RCPT", at: smtpAtRcpt, action: smtpDropThere, wantClass: runner.ClassTransient, wantCode: builtins.EmailName + ".send"},
		{
			name: "550 at MAIL", at: smtpAtMail, action: smtpRefuseThere, reply: reply550,
			wantClass: runner.ClassPermanent, wantCode: builtins.EmailName + ".address", wantReply: mailboxUnavailable,
		},
		{
			name: "550 at RCPT", at: smtpAtRcpt, action: smtpRefuseThere, reply: reply550,
			wantClass: runner.ClassPermanent, wantCode: builtins.EmailName + ".address", wantReply: mailboxUnavailable,
		},
		{
			name: "451 at MAIL", at: smtpAtMail, action: smtpRefuseThere, reply: "451 greylisted, try again later",
			wantClass: runner.ClassTransient, wantCode: builtins.EmailName + ".address", wantReply: greylisted,
		},
		{
			name: "452 at RCPT", at: smtpAtRcpt, action: smtpRefuseThere, reply: "452 too many recipients",
			wantClass: runner.ClassTransient, wantCode: builtins.EmailName + ".address", wantReply: tooManyRecipients,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			port, _ := scriptedSMTP(t, smtpScript{at: tt.at, action: tt.action, reply: tt.reply})

			mail, err := builtins.NewEmail(map[string]any{hostKey: loopbackHost, portKey: port, fromKey: testSender}, environ.Map(nil))
			if err != nil {
				t.Fatalf("new email: %v", err)
			}

			_, err = mail.Execute(t.Context(), emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))

			classified := classifiedError(t, err)
			if classified.Class != tt.wantClass || classified.Code != tt.wantCode {
				t.Fatalf("class/code = %v/%q, want %v/%q (%v)", classified.Class, classified.Code, tt.wantClass, tt.wantCode, err)
			}

			var gotReply int
			if reply, replied := errors.AsType[*textproto.Error](err); replied {
				gotReply = reply.Code
			}

			if gotReply != tt.wantReply {
				t.Fatalf("server reply code in the chain = %d, want %d (%v)", gotReply, tt.wantReply, err)
			}
		})
	}
}

// TestEmailDataFailureTakesItsClassFromTheReply covers a failure, all with the
// email.send code, when the DATA command opens the body and when the body
// ends. A 554 refuses the message for good, so it is permanent, while a 451
// asks for a later try and a dropped connection gave no reply, so both are
// transient.
func TestEmailDataFailureTakesItsClassFromTheReply(t *testing.T) {
	t.Parallel()

	// The reply lines the rows send, and the codes they expect back in the
	// chain.
	const (
		refusedAsSpam     = 554
		tryLater          = 451
		refusedAsSpamLine = "554 message refused as spam"
		tryLaterLine      = "451 try again later"
	)

	cases := []struct {
		name      string
		at        string
		reply     string
		action    smtpAction
		wantClass runner.ErrorClass
		wantReply int
	}{
		{name: "554 at DATA", at: smtpAtData, action: smtpRefuseThere, reply: refusedAsSpamLine, wantClass: runner.ClassPermanent, wantReply: refusedAsSpam},
		{name: "451 at DATA", at: smtpAtData, action: smtpRefuseThere, reply: tryLaterLine, wantClass: runner.ClassTransient, wantReply: tryLater},
		{name: "drop at DATA", at: smtpAtData, action: smtpDropThere, wantClass: runner.ClassTransient},
		{name: "554 at end of body", at: smtpAtDataEnd, action: smtpRefuseThere, reply: refusedAsSpamLine, wantClass: runner.ClassPermanent, wantReply: refusedAsSpam},
		{name: "451 at end of body", at: smtpAtDataEnd, action: smtpRefuseThere, reply: tryLaterLine, wantClass: runner.ClassTransient, wantReply: tryLater},
		{name: "drop at end of body", at: smtpAtDataEnd, action: smtpDropThere, wantClass: runner.ClassTransient},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			port, _ := scriptedSMTP(t, smtpScript{at: tt.at, action: tt.action, reply: tt.reply})

			mail, err := builtins.NewEmail(map[string]any{hostKey: loopbackHost, portKey: port, fromKey: testSender}, environ.Map(nil))
			if err != nil {
				t.Fatalf("new email: %v", err)
			}

			_, err = mail.Execute(t.Context(), emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))

			classified := classifiedError(t, err)
			if classified.Class != tt.wantClass || classified.Code != builtins.EmailName+".send" {
				t.Fatalf("class/code = %v/%q, want %v/email.send (%v)", classified.Class, classified.Code, tt.wantClass, err)
			}

			var gotReply int
			if reply, replied := errors.AsType[*textproto.Error](err); replied {
				gotReply = reply.Code
			}

			if gotReply != tt.wantReply {
				t.Fatalf("server reply code in the chain = %d, want %d (%v)", gotReply, tt.wantReply, err)
			}
		})
	}
}

// TestEmailCallerStopAfterTheBodyKeepsTheServersReply ends the caller's context
// once the server has the whole message, then lets the server answer. The
// server may already have accepted the message, so a reply inside the grace is
// the result: success for a 250, and the reply's own class for a refusal.
func TestEmailCallerStopAfterTheBodyKeepsTheServersReply(t *testing.T) {
	t.Parallel()

	// The reply codes the refusal rows expect back in the chain, and how long
	// the server waits after the stop before it answers. The wait is well inside
	// the runner's 2-second grace, and long enough that a close at the stop
	// always beats the reply.
	const (
		refused    = 554
		tryLater   = 451
		replyDelay = 200 * time.Millisecond
	)

	replies := []struct {
		name      string
		reply     string
		wantClass runner.ErrorClass
		wantReply int
	}{
		{name: "250 accepted", reply: "250 queued after the stop"},
		{name: "554 refused", reply: "554 refused after the stop", wantClass: runner.ClassPermanent, wantReply: refused},
		{name: "451 later", reply: "451 try again after the stop", wantClass: runner.ClassTransient, wantReply: tryLater},
	}

	for _, tt := range replies {
		for _, stop := range stopCases() {
			t.Run(tt.name+"/"+stop.name, func(t *testing.T) {
				t.Parallel()

				answer := make(chan struct{})
				port, arrived := scriptedSMTP(t, smtpScript{at: smtpAtDataEnd, action: smtpAnswerLater, reply: tt.reply, answer: answer, delay: replyDelay})

				mail, err := builtins.NewEmail(map[string]any{hostKey: loopbackHost, portKey: port, fromKey: testSender}, environ.Map(nil))
				if err != nil {
					t.Fatalf("new email: %v", err)
				}

				ended := &handEnded{done: make(chan struct{}), err: stop.cause}
				done := make(chan error, oneShotBufferSize)

				go func() {
					_, execErr := mail.Execute(ended, emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody}))
					done <- execErr
				}()

				select {
				case <-arrived:
				case execErr := <-done:
					t.Fatalf("execute ended before the server had the whole message: %v", execErr)
				}

				close(ended.done)
				close(answer)

				var execErr error

				select {
				case execErr = <-done:
				case <-time.After(promptStop):
					t.Fatalf("execute still waiting %v after the server answered", promptStop)
				}

				requireReplyVerdict(t, execErr, tt.wantClass, tt.wantReply)
			})
		}
	}
}

// requireReplyVerdict fails unless err is what the server's answer to the end
// of a message calls for: nil when wantReply is zero, and otherwise an
// email.send of wantClass with the reply's code in its chain.
func requireReplyVerdict(t *testing.T, err error, wantClass runner.ErrorClass, wantReply int) {
	t.Helper()

	if wantReply == 0 {
		if err != nil {
			t.Fatalf("execute = %v, want the accepted message reported as sent", err)
		}

		return
	}

	classified := classifiedError(t, err)
	if classified.Class != wantClass || classified.Code != builtins.EmailName+".send" {
		t.Fatalf("class/code = %v/%q, want %v/email.send (%v)", classified.Class, classified.Code, wantClass, err)
	}

	if reply, replied := errors.AsType[*textproto.Error](err); !replied || reply.Code != wantReply {
		t.Fatalf("error %v does not carry the server's %d reply", err, wantReply)
	}
}

// TestEmailLiveContextWaitsPastTheGraceForTheReply covers a slow server that
// answers 250 more than 2 seconds after the end of the message, with the
// caller's context live throughout. The grace applies only after a stop, so the
// runner keeps waiting and the send succeeds.
func TestEmailLiveContextWaitsPastTheGraceForTheReply(t *testing.T) {
	t.Parallel()

	// pastTheGrace is longer than the runner's 2-second grace.
	const pastTheGrace = 2500 * time.Millisecond

	answer := make(chan struct{})
	close(answer)

	port, _ := scriptedSMTP(t, smtpScript{at: smtpAtDataEnd, action: smtpAnswerLater, reply: "250 queued slowly", answer: answer, delay: pastTheGrace})

	mail, err := builtins.NewEmail(map[string]any{hostKey: loopbackHost, portKey: port, fromKey: testSender}, environ.Map(nil))
	if err != nil {
		t.Fatalf("new email: %v", err)
	}

	if _, err := mail.Execute(t.Context(), emailTask(map[string]any{toKey: testRecipient, bodyKey: testBody})); err != nil {
		t.Fatalf("execute = %v, want the slow 250 reported as sent", err)
	}
}
