package temporal_test

import (
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"async-file-storage/internal/domain"
	"async-file-storage/internal/temporal"
)

func TestDownloadWorkflow_FailedActivityMarksRequestError(t *testing.T) {
	store := newFakeStorage()
	store.rejectStatus = domain.StatusDone // every attempt fails at its last step

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(temporal.NewActivities(store))

	env.ExecuteWorkflow(temporal.DownloadWorkflow, 1, []string{okServer(t).URL + "/ok"}, 5*time.Second)

	if !env.IsWorkflowCompleted() || env.GetWorkflowError() == nil {
		t.Fatal("want the workflow to fail after the activity runs out of retries")
	}
	if store.requestStatus != domain.StatusError {
		t.Fatalf("request status: got %q, want ERROR so it does not stay PROCESS forever", store.requestStatus)
	}
}
