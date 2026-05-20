package logger

// Structured error codes for different modules
const (
	// Relay module
	CodeRelayUpstreamError    = "RELAY-001"
	CodeRelayRetryExhausted   = "RELAY-002"
	CodeRelayStreamError      = "RELAY-003"
	CodeRelayInvalidRequest   = "RELAY-004"
	CodeRelayUnauthorized     = "RELAY-005"
	CodeRelayForbidden        = "RELAY-006"
	CodeRelayBadRequest       = "RELAY-007"
	CodeRelayBadGateway       = "RELAY-008"

	// Circuit Breaker
	CodeCBOpen                = "CB-001"
	CodeCBHalfOpen            = "CB-002"
	CodeCBClosed              = "CB-003"
	CodeCBFailure             = "CB-004"

	// Health Check
	CodeHealthUnhealthy       = "HEALTH-001"
	CodeHealthRecovered       = "HEALTH-002"
	CodeHealthError           = "HEALTH-003"

	// Config
	CodeConfigInvalid         = "CONFIG-001"
	CodeConfigMissing         = "CONFIG-002"

	// Model
	CodeModelAliasNotFound    = "MODEL-001"
	CodeModelNotAllowed       = "MODEL-002"

	// Channel
	CodeChannelNotFound       = "CHANNEL-001"
	CodeChannelUnavailable    = "CHANNEL-002"
)