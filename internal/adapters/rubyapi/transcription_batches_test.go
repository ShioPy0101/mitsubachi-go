package rubyapi

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestClaimDispatchReadsEveryLeasedBatchOfTheGroup(t *testing.T) {
	body := `{"data":{"dispatch_id":"6f1c2b0e-8a3d-4c55-9a8e-2b7f3d1e0c4a","batches":[
		{"id":1,"job_id":10,"organization_id":3,"lease_token":"a","duration_ms":2000,"attempt":1,
		 "parts":[{"segment_id":101,"start_ms":0,"end_ms":2000,"source_start_ms":0,"source_end_ms":2000,"source_path":"/a.mp3"}]},
		{"id":2,"job_id":20,"organization_id":3,"lease_token":"b","duration_ms":1000,"attempt":2,
		 "parts":[{"segment_id":201,"start_ms":0,"end_ms":1000,"source_start_ms":0,"source_end_ms":1000,"source_path":"/b.mp3"}]}]}}`
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/internal/ai/v1/transcription_batches/claim_group" || req.Body != nil {
			t.Fatalf("unexpected claim request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	dispatch, err := client.ClaimDispatch(t.Context())
	if err != nil || dispatch == nil || dispatch.ID == "" || len(dispatch.Batches) != 2 ||
		dispatch.Batches[1].Token != "b" || dispatch.Batches[1].Attempt != 2 || dispatch.Batches[1].Parts[0].SourcePath != "/b.mp3" {
		t.Fatalf("unexpected dispatch %+v, error %v", dispatch, err)
	}

	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":null}`))}, nil
	})
	if dispatch, err := client.ClaimDispatch(t.Context()); err != nil || dispatch != nil {
		t.Fatalf("no ready batch must mean no dispatch: %+v %v", dispatch, err)
	}
}
