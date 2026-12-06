package temporal_test

import (
	"net/http"
	"net/http/httptest"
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
	env.RegisterActivity(newActivities(store))

	env.ExecuteWorkflow(temporal.DownloadWorkflow, 1, []string{okServer(t).URL + "/ok"}, 5*time.Second)

	if !env.IsWorkflowCompleted() || env.GetWorkflowError() == nil {
		t.Fatal("want the workflow to fail after the activity runs out of retries")
	}
	if store.requestStatus != domain.StatusError {
		t.Fatalf("request status: got %q, want ERROR so it does not stay PROCESS forever", store.requestStatus)
	}
}

func TestDownloadWorkflow_CanceledWorkflowMarksRequestError(t *testing.T) {
	testDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // still downloading when the workflow is canceled
		case <-r.Context().Done():
		case <-testDone: // the activity hears of the cancel only on a heartbeat, up to 24s later
		}
	}))
	defer srv.Close()
	defer close(testDone) // runs first, so Close need not wait for that heartbeat
	store := newFakeStorage()

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(newActivities(store))
	env.RegisterDelayedCallback(env.CancelWorkflow, time.Second) // e.g. "Cancel" in the Temporal UI

	env.ExecuteWorkflow(temporal.DownloadWorkflow, 1, []string{srv.URL}, time.Minute)

	if !env.IsWorkflowCompleted() {
		t.Fatal("want the workflow to finish after being canceled")
	}
	// The canceled attempt writes nothing, so only the workflow can move the request out of PROCESS.
	if store.requestStatus != domain.StatusError {
		t.Fatalf("request status: got %q, want ERROR so it does not stay PROCESS forever", store.requestStatus)
	}
}
