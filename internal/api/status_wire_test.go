package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/chadit/CairnOS/internal/api"
	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/cairnerr"
	"github.com/chadit/CairnOS/internal/messaging"
)

// GetRun on missingRun answers with a canonical error returned as built.
// SendMessage as unknownIdentity answers with one wrapped in "send message: %w".
const (
	missingRun             = "no-such-run"
	missingRunMessage      = "no run " + missingRun
	unknownIdentity        = "nobody"
	unknownIdentityMessage = `no messaging identity named "nobody" is configured`
	unknownIdentityTarget  = "#ops"
	unknownIdentityText    = "deploy finished"
	sendMessagePrefix      = "send message: "
	messagesPath           = "/v1/messages"
	sendToUnknownBody      = `{"identity":"nobody","to":"#ops","text":"deploy finished"}`
	notManagedRun          = "run-elsewhere"
	notManagedMessage      = "run " + notManagedRun + " was not started by this server; cancel it where it was started"
	cancelTaskPrefix       = "cancel task: "
)

// The canonical codes the two handler failures carry.
const (
	codeRunNotFound      = "api.run_not_found"
	codeIdentityNotFound = "api.identity_not_found"
)

// Each test runs the same two shapes of one canonical error.
const (
	caseReturnedAsBuilt = "returned as built"
	caseWrapped         = "wrapped with an operation"
)

// TestCanonicalErrorsReachGRPCClientsAsBuilt pins the code, message, and
// detail a gRPC client reads. A wrapped error keeps the code and detail, and
// its message is the operation over the status message, without the
// "rpc error: code = ..." text a status error's own Error method writes.
func TestCanonicalErrorsReachGRPCClientsAsBuilt(t *testing.T) {
	t.Parallel()

	fix := startServerWith(t, messaging.Extension(messaging.NewRegistry(), nil))

	cases := []struct {
		call        func(t *testing.T) error
		wantDetail  *cairnosv1.Error
		name        string
		wantMessage string
	}{
		{
			name: caseReturnedAsBuilt,
			call: func(t *testing.T) error {
				t.Helper()

				_, err := fix.workflow.GetRun(t.Context(), &cairnosv1.GetRunRequest{RunId: missingRun})

				return err
			},
			wantMessage: missingRunMessage,
			wantDetail:  &cairnosv1.Error{Code: codeRunNotFound, Message: missingRunMessage},
		},
		{
			name: caseWrapped,
			call: func(t *testing.T) error {
				t.Helper()

				_, err := cairnosv1.NewMessagingServiceClient(fix.conn).SendMessage(t.Context(),
					&cairnosv1.MessagingServiceSendMessageRequest{
						Identity: unknownIdentity, To: unknownIdentityTarget, Text: unknownIdentityText,
					})

				return err
			},
			wantMessage: sendMessagePrefix + unknownIdentityMessage,
			wantDetail:  &cairnosv1.Error{Code: codeIdentityNotFound, Message: unknownIdentityMessage},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := status.Convert(tt.call(t))

			if got.Code() != codes.NotFound || got.Message() != tt.wantMessage {
				t.Fatalf("status = %v %q, want NotFound %q", got.Code(), got.Message(), tt.wantMessage)
			}

			requireOneDetail(t, got, tt.wantDetail)
		})
	}
}

// TestCanonicalErrorsReachGatewayClientsAsBuilt pins the HTTP envelope for the
// same two failures. The gateway takes the envelope message from the detail,
// so a wrap leaves the body exactly as a native handler's.
func TestCanonicalErrorsReachGatewayClientsAsBuilt(t *testing.T) {
	t.Parallel()

	fix := startServerWith(t, messaging.Extension(messaging.NewRegistry(), nil))

	cases := []struct {
		name        string
		wantCode    string
		wantMessage string
		call        gatewayCall
	}{
		{
			name:        caseReturnedAsBuilt,
			call:        gatewayCall{method: http.MethodGet, url: fix.httpBase + "/v1/runs/" + missingRun},
			wantCode:    codeRunNotFound,
			wantMessage: missingRunMessage,
		},
		{
			name:        caseWrapped,
			call:        gatewayCall{method: http.MethodPost, url: fix.httpBase + messagesPath, body: sendToUnknownBody},
			wantCode:    codeIdentityNotFound,
			wantMessage: unknownIdentityMessage,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, body := httpDo(t, fix.transport, tt.call)
			if code != http.StatusNotFound {
				t.Fatalf("HTTP status = %d (%s), want 404", code, body)
			}

			var envelope struct {
				Status string `json:"status"`
				Error  struct {
					Details map[string]any `json:"details"`
					Code    string         `json:"code"`
					Message string         `json:"message"`
				} `json:"error"`
			}

			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Fatalf("parse error envelope %q: %v", body, err)
			}

			if envelope.Status != statusError || envelope.Error.Code != tt.wantCode ||
				envelope.Error.Message != tt.wantMessage || len(envelope.Error.Details) != 0 {
				t.Fatalf("envelope = %s, want code %q, message %q, no details", body, tt.wantCode, tt.wantMessage)
			}
		})
	}
}

// TestCanonicalErrorsAnswerStatusReaders runs the in-process readers the
// module calls on these errors. Each one finds the status the handler built,
// whether the error arrives as built or wrapped.
func TestCanonicalErrorsAnswerStatusReaders(t *testing.T) {
	t.Parallel()

	built := api.CanonicalStatus(&cairnerr.Error{Code: api.CodeRunNotManaged, Message: notManagedMessage})

	cases := []struct {
		err         error
		name        string
		wantMessage string
	}{
		{name: caseReturnedAsBuilt, err: built, wantMessage: notManagedMessage},
		{name: caseWrapped, err: fmt.Errorf("cancel task: %w", built), wantMessage: cancelTaskPrefix + notManagedMessage},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if code := status.Code(tt.err); code != codes.FailedPrecondition {
				t.Fatalf("status.Code = %v, want FailedPrecondition", code)
			}

			fromError, isStatus := status.FromError(tt.err)
			if !isStatus || fromError.Message() != tt.wantMessage {
				t.Fatalf("status.FromError = %q, %t, want %q, true", fromError.Message(), isStatus, tt.wantMessage)
			}

			carrier, found := errors.AsType[interface {
				error
				GRPCStatus() *status.Status
			}](tt.err)
			if !found || carrier.GRPCStatus().Code() != codes.FailedPrecondition {
				t.Fatal("errors.AsType found no FailedPrecondition status")
			}

			requireOneDetail(t, status.Convert(tt.err),
				&cairnosv1.Error{Code: "api.run_not_managed", Message: notManagedMessage})
		})
	}
}

// requireOneDetail fails unless the status carries exactly the one canonical
// detail want.
func requireOneDetail(t *testing.T, got *status.Status, want *cairnosv1.Error) {
	t.Helper()

	details := got.Details()
	if len(details) != 1 {
		t.Fatalf("details = %v, want exactly %v", details, want)
	}

	detail, isCanonical := details[0].(*cairnosv1.Error)
	if !isCanonical || !proto.Equal(detail, want) {
		t.Fatalf("detail = %v, want %v", details[0], want)
	}
}
