package workflow

import (
	"time"

	"go.temporal.io/sdk/temporal"
)

// RetryPolicy defines the default retry policy for activities
var RetryPolicy = temporal.RetryPolicy{
	InitialInterval:    time.Minute,
	BackoffCoefficient: 1.5,
	MaximumInterval:    5 * time.Minute,
	MaximumAttempts:    5,
}

// SiteRetryPolicy is used for page fetches from the source site. It retries
// rarely and with long pauses: hammering the site while it is unreachable
// risks getting, or prolonging, an IP ban.
var SiteRetryPolicy = temporal.RetryPolicy{
	InitialInterval:    10 * time.Minute,
	BackoffCoefficient: 2,
	MaximumAttempts:    3,
}

const (
	// downloadPause is the delay between consecutive PDF requests
	downloadPause = 2 * time.Second
	// maxConsecutiveFailures stops a run when the site looks unreachable
	maxConsecutiveFailures = 3
)

// NoRetryPolicy disables retries for activities that should not be retried (e.g., 404 errors)
var NoRetryPolicy = temporal.RetryPolicy{
	MaximumAttempts: 1,
}

// TaskQueue is the Temporal task queue name
const TaskQueue = "ro-dosar-queue"
