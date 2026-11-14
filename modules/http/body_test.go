// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
)

func TestHTTPStarlarkBodyEncoding(t *testing.T) {
	for _, tc := range []struct {
		name, verb, argument, text, parts string
	}{
		{name: "literal", verb: "post", argument: `, body = "raw"`, text: `"raw"`},
		{name: "omitted", verb: "post_result"},
		{name: "empty", verb: "put", argument: `, body = ""`},
		{name: "single part", verb: "patch", argument: `, body = [http.part("part", text="{}")]`, parts: `[{"field":"part","content_type":"text/plain","body":"{}"}]`},
		{name: "tuple repeated names", verb: "post", argument: `, body = (http.part("part", text="{secret:PART_LITERAL}"), http.part("part", text=""))`, parts: `[{"field":"part","content_type":"text/plain","body":"{secret:PART_LITERAL}"},{"field":"part","content_type":"text/plain","body":""}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, activities atomic.Int32
			server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				requests.Add(1)
				if tc.parts != "" {
					reader, err := r.MultipartReader()
					if err != nil {
						t.Error(err)
						return
					}
					var expected []struct {
						Field, Body string
						ContentType string `json:"content_type"`
					}
					if err := json.Unmarshal([]byte(tc.parts), &expected); err != nil {
						t.Error(err)
						return
					}
					for _, want := range expected {
						part, err := reader.NextPart()
						if err != nil {
							t.Error(err)
							return
						}
						data, err := io.ReadAll(part)
						if err != nil || string(data) != want.Body || part.FormName() != want.Field || part.Header.Get("Content-Type") != want.ContentType {
							t.Errorf("multipart part = %s, %v, want %+v", data, err, want)
						}
					}
					if _, err := reader.NextPart(); err != io.EOF {
						t.Errorf("extra multipart data: %v", err)
					}
				} else {
					data, err := io.ReadAll(r.Body)
					want := ""
					if tc.text != "" {
						want = "raw"
					}
					if err != nil || string(data) != want || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("raw body/type = %q/%q, error=%v", data, r.Header.Get("Content-Type"), err)
					}
				}
				w.WriteHeader(201)
			}))
			defer server.Close()
			call := fmt.Sprintf("http.%s(%q%s, retry = False)", tc.verb, server.URL, tc.argument)
			script := "def run():\n    return " + call
			if tc.verb == "post_result" {
				script = "def run():\n    response, error = " + call + "\n    if error:\n        fail(error)\n    return response"
			}
			response, err := executeMultipartScript(t, script, nil, 0, nil, func(env *testsuite.TestWorkflowEnvironment) {
				env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, values converter.EncodedValues) {
					activities.Add(1)
					var args struct{ Body, Multipart json.RawMessage }
					if err := values.Get(&args); err != nil {
						t.Error(err)
					}
					wantHeartbeat := time.Duration(0)
					if tc.parts != "" {
						wantHeartbeat = multipartHeartbeatTimeout
					}
					if info.HeartbeatTimeout != wantHeartbeat {
						t.Errorf("heartbeat timeout = %v, want %v", info.HeartbeatTimeout, wantHeartbeat)
					}
					if string(args.Body) != tc.text || string(args.Multipart) != tc.parts || info.ActivityType.Name != "http/"+strings.TrimSuffix(tc.verb, "_result") {
						t.Errorf("recorded body/type = %s/%s/%s", args.Body, args.Multipart, info.ActivityType.Name)
					}
				})
			})
			if err != nil || response == nil || response.StatusCode != 201 || requests.Load() != 1 || activities.Load() != 1 {
				t.Fatalf("response=%+v error=%v requests=%d activities=%d", response, err, requests.Load(), activities.Load())
			}
		})
	}
}

func TestEmptyMultipartCannotBecomeText(t *testing.T) {
	for _, descriptor := range []any{nil, []any{}, []any{(*multipartPart)(nil)}} {
		if _, err := parseRequestBody(descriptor); err == nil {
			t.Fatal("empty multipart accepted by body parser")
		}
	}
	if err := (requestBody{Multipart: []multipartPart{}}).Validate(); err == nil {
		t.Fatal("empty native multipart accepted")
	}
	text, err := parseRequestBody("")
	if err != nil || text.Multipart != nil {
		t.Fatalf("empty string must remain a valid text body: %+v, %v", text, err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		requests.Add(1)
		w.WriteHeader(201)
	}))
	defer server.Close()
	a := &activities{client: server.Client(), timeout: time.Second}
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivityWithOptions(a.Post, activity.RegisterOptions{Name: "http/post"})
	// Raw JSON preserves the invalid empty list through the actual activity
	// decoder, rather than omitting it while marshaling a current Go value.
	invalid := json.RawMessage(fmt.Sprintf(`{"url":%q,"multipart":[]}`, server.URL))
	if _, err := env.ExecuteActivity("http/post", invalid); err == nil || requests.Load() != 0 {
		t.Fatalf("empty serialized multipart: error=%v requests=%d", err, requests.Load())
	}
	if _, err := env.ExecuteActivity("http/post", requestActivityArgs{URL: server.URL}); err != nil || requests.Load() != 1 {
		t.Fatalf("empty text control: error=%v requests=%d", err, requests.Load())
	}
}
