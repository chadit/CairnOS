package api_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/chadit/CairnOS/internal/api"
	cairnosv1 "github.com/chadit/CairnOS/internal/api/gen/cairnos/v1"
	"github.com/chadit/CairnOS/internal/nettest"
	"github.com/chadit/CairnOS/internal/vault"
)

// wireInternal is the canonical code the vault mapping expects on the wire for
// a store failure that is not the caller's.
const wireInternal = "api.internal"

// refusingVault is a vault.Store whose Put fails with one fixed error. It
// reaches errors a real store produces only from the CLI, such as invalid
// UTF-8, which the gRPC decoder refuses before a handler runs. Only Put is
// called; the embedded store is nil.
type refusingVault struct {
	vault.Store

	err error
}

func (r refusingVault) Put(context.Context, *vault.Document) (string, error) {
	return "", r.err
}

// startVaultOnly boots a server with only the vault service, backed by store,
// and returns a connection to it.
func startVaultOnly(t *testing.T, store vault.Store) *grpc.ClientConn {
	t.Helper()

	transport := nettest.NewNetwork()
	server := api.NewServer(&api.Config{
		Transport: transport,
		GRPCAddr:  loopbackEphemeral,
		HTTPAddr:  loopbackEphemeral,
		Vault:     store,
		Logger:    slog.New(slog.DiscardHandler),
	})

	startAndCleanup(t, server)

	return transport.DialGRPC(t, server.GRPCAddr())
}

// TestPutDocumentMapsStoreErrors pins the wire code PutDocument answers with
// for each vault store error. A caller's bad input must read as the caller's
// problem, and each status keeps the store's own text.
func TestPutDocumentMapsStoreErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err      error
		name     string
		wantWire string
		wantCode codes.Code
	}{
		{
			name:     "invalid text",
			err:      fmt.Errorf("%w: link %q", vault.ErrInvalidText, "bad\xffid"),
			wantCode: codes.InvalidArgument,
			wantWire: api.CodeInvalidArgument,
		},
		{
			name:     "other store failure",
			err:      errors.New("disk full"),
			wantCode: codes.Internal,
			wantWire: wireInternal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := cairnosv1.NewVaultServiceClient(startVaultOnly(t, refusingVault{err: tt.err}))

			_, err := client.PutDocument(t.Context(), &cairnosv1.PutDocumentRequest{Document: &cairnosv1.VaultDocument{Title: vaultTitle}})

			got := status.Convert(err)
			if got.Code() != tt.wantCode {
				t.Errorf("code = %v, want %v", got.Code(), tt.wantCode)
			}

			if wire := canonicalCode(t, err); wire != tt.wantWire {
				t.Errorf("canonical code = %q, want %q", wire, tt.wantWire)
			}

			if got.Message() != tt.err.Error() {
				t.Errorf("message = %q, want the store's own %q", got.Message(), tt.err.Error())
			}
		})
	}
}
