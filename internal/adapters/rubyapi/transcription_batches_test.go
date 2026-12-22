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
		!jobs[1].Exclusive || jobs[1].Parts[0].SourceStartMS != 5000 {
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
