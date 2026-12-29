package workflow

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"ro-dosar/internal/activity"
	"ro-dosar/pkg/parser"
)

func stubActivity(env *testsuite.TestWorkflowEnvironment, name string, fn interface{}) {
	env.RegisterActivityWithOptions(fn, sdkactivity.RegisterOptions{Name: name})
}

func stubListing(env *testsuite.TestWorkflowEnvironment, files int) {
	stubActivity(env, "FetchPage", func(context.Context, activity.FetchPageInput) (*activity.FetchPageOutput, error) {
		return &activity.FetchPageOutput{}, nil
	})
	stubActivity(env, "ExtractPDFLinks", func(context.Context, activity.ExtractPDFLinksInput) (*activity.ExtractPDFLinksOutput, error) {
		out := &activity.ExtractPDFLinksOutput{}
		for i := 0; i < files; i++ {
			out.Links = append(out.Links, parser.PDFLink{URL: fmt.Sprintf("https://example.test/%d.pdf", i)})
		}
		return out, nil
	})
}

func runParsePage(t *testing.T, files int, child func(workflow.Context, ProcessFileWorkflowInput) (*ProcessFileWorkflowOutput, error)) ParsePageWorkflowOutput {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	stubListing(env, files)
	env.RegisterWorkflowWithOptions(child, workflow.RegisterOptions{Name: "ProcessFileWorkflow"})
	env.ExecuteWorkflow(ParsePageWorkflow, ParsePageWorkflowInput{URL: "https://example.test/"})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var out ParsePageWorkflowOutput
	if err := env.GetWorkflowResult(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestParsePageWorkflow_ProcessesFilesOneAtATimeWithPauses(t *testing.T) {
	running, maxRunning := 0, 0
	var starts []time.Time
	out := runParsePage(t, 4, func(ctx workflow.Context, _ ProcessFileWorkflowInput) (*ProcessFileWorkflowOutput, error) {
		starts = append(starts, workflow.Now(ctx))
		running++
		maxRunning = max(maxRunning, running)
		err := workflow.Sleep(ctx, time.Second)
		running--
		return &ProcessFileWorkflowOutput{Processed: true}, err
	})

	if out.ProcessedFiles != 4 || len(out.Errors) != 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if maxRunning != 1 {
		t.Errorf("expected one file at a time, got %d", maxRunning)
	}
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(starts[i-1]); gap < time.Second+downloadPause {
			t.Errorf("file %d started only %v after the previous one", i, gap)
		}
	}
}

func TestParsePageWorkflow_StopsWhenSiteLooksUnreachable(t *testing.T) {
	calls := 0
	out := runParsePage(t, 20, func(workflow.Context, ProcessFileWorkflowInput) (*ProcessFileWorkflowOutput, error) {
		calls++
		if calls == 2 { // a success in between resets the counter
			return &ProcessFileWorkflowOutput{Skipped: true}, nil
		}
		return nil, temporal.NewNonRetryableApplicationError("unreachable", "test", errors.New("timeout"))
	})

	if want := 2 + maxConsecutiveFailures; calls != want {
		t.Errorf("expected to stop after %d files, processed %d", want, calls)
	}
	if want := 1 + maxConsecutiveFailures + 1; len(out.Errors) != want {
		t.Errorf("expected %d errors including the stop notice, got %v", want, out.Errors)
	}
}

func TestProcessFileWorkflow_ETag(t *testing.T) {
	tests := []struct {
		name     string
		known    activity.CheckFileHashOutput
		download activity.DownloadPDFOutput
		wantSave *activity.SaveParsedFileInput
	}{
		{
			name:     "not modified: nothing is saved",
			known:    activity.CheckFileHashOutput{Exists: true, CurrentHash: "h", ETag: `"v1"`},
			download: activity.DownloadPDFOutput{ETag: `"v1"`, NotModified: true},
		},
		{
			name:     "same content without a known etag: etag is remembered",
			known:    activity.CheckFileHashOutput{Exists: true, CurrentHash: "h"},
			download: activity.DownloadPDFOutput{Hash: "h", ETag: `"v1"`},
			wantSave: &activity.SaveParsedFileInput{URI: "u", Hash: "h", ETag: `"v1"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			var sent activity.DownloadPDFInput
			var saved *activity.SaveParsedFileInput
			stubActivity(env, "CheckFileHash", func(context.Context, activity.CheckFileHashInput) (*activity.CheckFileHashOutput, error) {
				return &tt.known, nil
			})
			stubActivity(env, "DownloadPDF", func(_ context.Context, in activity.DownloadPDFInput) (*activity.DownloadPDFOutput, error) {
				sent = in
				return &tt.download, nil
			})
			stubActivity(env, "SaveParsedFile", func(_ context.Context, in activity.SaveParsedFileInput) error {
				saved = &in
				return nil
			})

			env.ExecuteWorkflow(ProcessFileWorkflow, ProcessFileWorkflowInput{PDFLink: parser.PDFLink{URL: "u"}})

			var out ProcessFileWorkflowOutput
			if err := env.GetWorkflowResult(&out); err != nil {
				t.Fatal(err)
			}
			if !out.Skipped {
				t.Errorf("expected the file to be skipped, got %+v", out)
			}
			if sent.ETag != tt.known.ETag {
				t.Errorf("expected known etag %q to be sent, got %q", tt.known.ETag, sent.ETag)
			}
			if (saved == nil) != (tt.wantSave == nil) || (saved != nil && *saved != *tt.wantSave) {
				t.Errorf("saved %+v, want %+v", saved, tt.wantSave)
			}
		})
	}
}
