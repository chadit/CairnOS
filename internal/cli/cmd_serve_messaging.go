package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/chadit/CairnOS/internal/api"
	"github.com/chadit/CairnOS/internal/messaging"
	"github.com/chadit/CairnOS/internal/runner/builtins"
	"github.com/chadit/CairnOS/internal/telemetry"
	"github.com/chadit/CairnOS/pkg/runner"
)

// messagingRoute is the gateway path the send service answers on, printed at
// startup beside the other listeners so an operator sees it without reading the
// swagger.
const messagingRoute = "/v1/messages"

// attachMessagingServe mounts the send service on the API server, so the CLI,
// external engines, and any other HTTP caller reach the same identities the bridge answers
// on. It mounts unconditionally: the registry is still empty here because the
// bridges connect later, and an empty registry answers ListIdentities with an
// empty list rather than a missing route.
func attachMessagingServe(apiCfg *api.Config, registry *messaging.Registry, tel *telemetry.Telemetry) {
	apiCfg.Extensions = append(apiCfg.Extensions, messaging.Extension(registry, tel.Recorder()))
}

// MessageSenderAdapter maps the identity registry onto the narrow seam the
// message runner drives, keeping internal/runner/builtins free of any messaging
// import the way bridgeMetricsAdapter keeps internal/bridge free of telemetry.
type MessageSenderAdapter struct {
	registry *messaging.Registry
	logger   *slog.Logger
}

// NewMessageSender builds serve's send adapter. It is exported so a test drives
// the message runner through the same error translation serve applies.
func NewMessageSender(registry *messaging.Registry, logger *slog.Logger) *MessageSenderAdapter {
	return &MessageSenderAdapter{registry: registry, logger: logger}
}

// Send resolves the identity and the target, then posts. Both resolution
// failures are permanent: a retry sends the same unknown identity to the same
// unparseable target, so the engine should fail the action rather than queue it
// again.
func (s *MessageSenderAdapter) Send(ctx context.Context, msg builtins.OutgoingMessage) (string, error) {
	sender, known := s.registry.Get(msg.Identity)
	if !known {
		return "", &runner.Error{
			Class:   runner.ClassPermanent,
			Code:    "message.identity_not_found",
			Message: fmt.Sprintf("no messaging identity named %q is configured", msg.Identity),
		}
	}

	target, err := messaging.ParseTarget(msg.To)
	if err != nil {
		return "", &runner.Error{Class: runner.ClassPermanent, Code: "message.bad_target", Message: err.Error(), Cause: err}
	}

	ref, err := sender.Send(ctx, target, msg.Text, msg.Thread)
	if err != nil {
		s.logger.WarnContext(ctx, "message runner send failed",
			"identity", msg.Identity, "target", target.String(), "error", err)

		if errors.Is(err, messaging.ErrThreadNotFound) {
			err = fmt.Errorf("%w: %w", builtins.ErrMessageThreadMissing, err)
		}

		return "", fmt.Errorf("send as %q to %s: %w", msg.Identity, target, err)
	}

	return ref.PostID, nil
}
