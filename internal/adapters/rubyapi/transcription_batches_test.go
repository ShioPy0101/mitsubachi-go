package rubyapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

func TestBulkBatchCallsSendOneRequestEach(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	answers := map[string]string{
		"lease": `{"data":[
			{"id":1,"job_id":10,"organization_id":3,"membership_id":7,"lease_token":"a","duration_ms":2000,"attempt":1,
			 "source_path":"/a.wav","parts":[{"start_ms":0,"end_ms":2000,"source_start_ms":0,"source_end_ms":2000}]},
			{"id":2,"job_id":20,"organization_id":3,"membership_id":8,"lease_token":"b","duration_ms":1000,"attempt":2,
			 "source_path":"/b.wav","exclusive":true,"parts":[{"start_ms":0,"end_ms":1000,"source_start_ms":5000,"source_end_ms":6000}]}]}`,
		"permit": `{"data":[{"id":1,"status":"permitted"},{"id":2,"status":"rejected","reason":"analysis_limit"}]}`,
		"report": `{"data":[{"id":1,"status":"saved"},{"id":2,"status":"unavailable"}]}`,
	}
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		action := strings.TrimPrefix(req.URL.Path, "/internal/ai/v1/transcription_batches/")
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || req.Header.Get("X-AI-Lease") != "" {
			t.Fatalf("bulk calls carry leases in the body: %v", err)
		}
		paths, bodies = append(paths, action), append(bodies, body)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answers[action]))}, nil
	})}}

	jobs, err := client.LeaseBatches(t.Context(), transcriptionbatch.Lease{Limit: 40, PerOwner: 20, Order: "fair"})
	if err != nil || len(jobs) != 2 || jobs[1].MembershipID != 8 || jobs[1].Token != "b" || jobs[1].SourcePath != "/b.wav" ||
		jobs[1].Parts[0].SourceStartMS != 5000 {
		t.Fatalf("unexpected lease %+v %v", jobs, err)
	}
	permits, err := client.PermitBatches(t.Context(), jobs)
	if err != nil || len(permits) != 2 || permits[1].Status != "rejected" {
		t.Fatalf("unexpected permits %+v %v", permits, err)
	}
	err = client.ReportBatches(t.Context(), []transcriptionbatch.Report{
		{ID: 1, Token: "a", Outcome: "completed", Payload: transcriptionbatch.Result{}},
		{ID: 2, Token: "b", Outcome: "released"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, ",") != "lease,permit,report" || bodies[0]["per_owner"] != float64(20) ||
		len(bodies[1]["batches"].([]any)) != 2 || len(bodies[2]["reports"].([]any)) != 2 {
		t.Fatalf("unexpected requests %v %v", paths, bodies)
	}
}

func TestSubmissionCallsExchangeThePlanAndToleratesARubyWithoutThem(t *testing.T) {
	var body map[string]any
	answers := map[string]string{
		"/internal/ai/v1/transcription_submissions/claim": `{"data":{"id":5,"organization_id":3,"request_max_audio_ms":60000,"request_max_recordings":4,
			"recordings":[{"job_id":10,"audio_speed":1.5,"maximum_pause_ms":600,"batches":[{"id":1,"duration_ms":2000,
			"parts":[{"start_ms":0,"end_ms":2000,"source_start_ms":0,"source_end_ms":2000}]}]}]}}`,
		"/internal/ai/v1/transcription_submissions/5/plan":   `{"data":null}`,
		"/internal/ai/v1/transcription_batches/lease_groups": `{"data":[{"id":1,"job_id":10,"submission_id":5,"dispatch_group":2,"maximum_pause_ms":600,"lease_token":"a"}]}`,
	}
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		answer, ok := answers[req.URL.Path]
		if !ok {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
		body = nil
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})}}

	submission, err := client.ClaimSubmission(t.Context())
	if err != nil || submission == nil || submission.RequestMaxRecordings != 4 || submission.Recordings[0].AudioSpeed.Value() != 1.5 ||
		submission.Recordings[0].MaximumPauseMS != 600 ||
		submission.Recordings[0].Batches[0].Parts[0].SourceEndMS != 2000 {
		t.Fatalf("unexpected submission %+v %v", submission, err)
	}
	plan := transcriptionbatch.SubmissionPlan{BatchIDs: []int64{1}, Groups: [][]transcriptionbatch.PlannedBatch{{{JobID: 10,
		RecognitionBatch: submission.Recordings[0].Batches[0].RecognitionBatch}}}}
	if err := client.SaveSubmissionPlan(t.Context(), 5, plan); err != nil {
		t.Fatal(err)
	}
	group := body["groups"].([]any)[0].([]any)[0].(map[string]any)
	if group["job_id"] != float64(10) || group["duration_ms"] != float64(2000) || len(group["parts"].([]any)) != 1 {
		t.Fatalf("unexpected plan %v", body)
	}
	jobs, err := client.LeaseRequests(t.Context(), 3)
	if err != nil || len(jobs) != 1 || jobs[0].SubmissionID != 5 || jobs[0].DispatchGroup != 2 || body["limit"] != float64(3) {
		t.Fatalf("unexpected lease %+v %v", jobs, err)
	}

	clear(answers)
	if submission, err := client.ClaimSubmission(t.Context()); submission != nil || err != nil {
		t.Fatalf("an older Ruby has no submissions: %+v %v", submission, err)
	}
	if jobs, err := client.LeaseRequests(t.Context(), 1); len(jobs) != 0 || err != nil {
		t.Fatalf("an older Ruby has no planned requests: %+v %v", jobs, err)
	}
}
