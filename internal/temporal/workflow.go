package temporal

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// DownloadWorkflow orchestrates the file downloading process.
// Now it takes requestID to track progress in the database.
func DownloadWorkflow(ctx workflow.Context, requestID int, urls []string, timeout time.Duration) ([]string, error) {
	// Define Activity options: timeout and retry policy
	options := workflow.ActivityOptions{
		StartToCloseTimeout: timeout + time.Minute,
		// The activity heartbeats every heartbeatInterval; a worker that dies is retried after this,
		// not after StartToCloseTimeout (up to an hour).
		HeartbeatTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, options)

	logger := workflow.GetLogger(ctx)
	logger.Info("Workflow started", "RequestID", requestID, "URLCount", len(urls))

	// Define our activities container
	var a *Activities

	// Execute the downloading activity
	var results []string
	err := workflow.ExecuteActivity(ctx, a.DownloadFilesActivity, requestID, urls, timeout).Get(ctx, &results)

	if err != nil {
		logger.Error("Workflow failed", "Error", err)
		// Without this the request would stay PROCESS forever. The DB being down is a likely
		// cause of the failure, so keep retrying for a while instead of a fixed few attempts.
		// Disconnected: if the workflow itself was canceled, ctx is too and nothing would run.
		disconnected, _ := workflow.NewDisconnectedContext(ctx)
		failCtx := workflow.WithActivityOptions(disconnected, workflow.ActivityOptions{
			StartToCloseTimeout:    30 * time.Second,
			ScheduleToCloseTimeout: time.Hour,
			RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: time.Minute},
		})
		if markErr := workflow.ExecuteActivity(failCtx, a.MarkRequestFailedActivity, requestID).Get(failCtx, nil); markErr != nil {
			logger.Error("Could not mark request as ERROR", "RequestID", requestID, "Error", markErr)
		}
		return nil, err
	}

	logger.Info("Workflow completed successfully", "RequestID", requestID)
	return results, nil
}
