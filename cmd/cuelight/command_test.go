package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	operator "github.com/selfdrivingjazz/cuelight/internal/client"
)

// newAPIServer serves handler at /api/v1, where a bare --server origin points.
func newAPIServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.StripPrefix("/api/v1", handler))
}

func TestNodeListJSONAndHumanOutput(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/nodes" {
			t.Errorf("request = %s %s", request.Method, request.URL.Path)
		}
		response.Header().Set("Content-Type", "application/json")
		fmt.Fprint(response, `{"items":[{"id":"node-1","name":"Lobby","credentialState":"active","desiredGeneration":3,"observedGeneration":2}]}`)
	}))
	defer server.Close()

	human := executeCLI(t, server, nil, "node", "list")
	if human.code != exitOK || !strings.Contains(human.stdout, "ID\tNAME") || !strings.Contains(human.stdout, "node-1\tLobby\tactive\t3\t2") {
		t.Fatalf("human result = %#v", human)
	}
	machine := executeCLI(t, server, nil, "--json", "node", "list")
	if machine.code != exitOK {
		t.Fatalf("code = %d, stderr = %s", machine.code, machine.stderr)
	}
	var output struct {
		Items []operator.Node `json:"items"`
	}
	if err := json.Unmarshal([]byte(machine.stdout), &output); err != nil {
		t.Fatalf("JSON output: %v", err)
	}
	if len(output.Items) != 1 || output.Items[0].ID != "node-1" {
		t.Fatalf("output = %#v", output)
	}
}

func TestProblemRenderingHasStableExitCategories(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/problem+json")
		response.WriteHeader(http.StatusNotFound)
		fmt.Fprint(response, `{"type":"https://cuelight.test/problems/not-found","title":"Node not found","status":404,"detail":"no such node","correlationId":"corr-42"}`)
	}))
	defer server.Close()

	human := executeCLI(t, server, nil, "node", "show", "missing")
	if human.code != exitNotFound || human.stdout != "" || !strings.Contains(human.stderr, "Node not found: no such node (HTTP 404) [correlation corr-42]") {
		t.Fatalf("human result = %#v", human)
	}
	machine := executeCLI(t, server, nil, "--json", "node", "show", "missing")
	if machine.code != exitNotFound {
		t.Fatalf("code = %d", machine.code)
	}
	var problem operator.Problem
	if err := json.Unmarshal([]byte(machine.stderr), &problem); err != nil {
		t.Fatalf("problem JSON: %v", err)
	}
	if problem.Status != 404 || problem.CorrelationID != "corr-42" {
		t.Fatalf("problem = %#v", problem)
	}
}

func TestSecretsPrintOnlyFromCreationCommands(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/admin-tokens":
			fmt.Fprint(response, `{"items":[{"id":"token-1","prefix":"cab_123","scopes":["node_read"],"revoked":false,"secret":"must-not-print"}]}`)
		case "/enrollment-tokens":
			response.WriteHeader(http.StatusCreated)
			fmt.Fprint(response, `{"id":"enroll-1","secret":"one-time-secret","expiresAt":"2030-01-01T00:00:00Z"}`)
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	listed := executeCLI(t, server, nil, "--json", "token", "list")
	if listed.code != exitOK || strings.Contains(listed.stdout, "must-not-print") || strings.Contains(listed.stdout, "secret") {
		t.Fatalf("token list leaked secret: %#v", listed)
	}
	configured := executeCLI(t, server, nil, "--json", "config")
	if configured.code != exitOK || strings.Contains(configured.stdout, "operator-secret") {
		t.Fatalf("config leaked secret: %#v", configured)
	}
	created := executeCLI(t, server, nil, "--json", "enrollment-token", "create", "--idempotency-key", "0123456789abcdef")
	if created.code != exitOK || !strings.Contains(created.stdout, "one-time-secret") {
		t.Fatalf("creation omitted secret: %#v", created)
	}
}

func TestEditorRevokeLeavesOtherTokensAlone(t *testing.T) {
	var revoked []string
	server := newAPIServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/admin-tokens" {
			fmt.Fprint(w, `{"items":[{"id":"other","scopes":["security_admin"]},{"id":"old","scopes":["library_edit"],"revoked":true},{"id":"live","scopes":["library_edit"]}]}`)
			return
		}
		revoked = append(revoked, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	if got := executeCLI(t, server, nil, "editor-links", "revoke", "--id", "other"); got.code != exitNotFound {
		t.Fatalf("non-editor token was selectable: %+v", got)
	}
	got := executeCLI(t, server, nil, "--json", "editor-links", "revoke", "--all")
	if got.code != exitOK || !strings.Contains(got.stdout, `"revoked": 1`) || fmt.Sprint(revoked) != "[POST /admin-tokens/live/revoke]" {
		t.Fatalf("unexpected revocations: %v, %+v", revoked, got)
	}
}

func TestAppAssetGrantCLI(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /app-assets/grants":
			var scope operator.AppAssetScope
			if err := json.NewDecoder(r.Body).Decode(&scope); err != nil || scope.AppMediaID != "web" || scope.AppOrigin != "https://app.example" {
				t.Error("wrong grant scope", scope, err)
			}
			if scope.DeploymentID == "managed" {
				if !scope.ReadyFiles || len(scope.MediaIDs) != 0 {
					t.Error("missing ready-file scope", scope)
				}
			} else if scope.DeploymentID != "deployment" || scope.ReadyFiles || strings.Join(scope.MediaIDs, ",") != "video,audio" {
				t.Error("expected a fixed file list", scope)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"grant","deploymentId":"deployment","token":"once-only"}`)
		case "GET /app-assets/grants":
			fmt.Fprint(w, `{"items":[{"id":"grant","deploymentId":"deployment","appMediaId":"web","appOrigin":"https://app.example","mediaIds":["video","audio"],"token":"must-not-print"}]}`)
		case "DELETE /app-assets/grants/grant":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	created := executeCLI(t, server, nil, "--json", "app-assets", "grant", "--app-media-id", "web", "--app-origin", "https://app.example", "--deployment-id", "deployment", "--media-ids", "video, audio")
	if created.code != exitOK || !strings.Contains(created.stdout, "once-only") || strings.Contains(created.stderr, "once-only") {
		t.Fatal("grant secret not returned once on stdout")
	}
	managed := []string{"app-assets", "grant", "--app-media-id", "web", "--app-origin", "https://app.example", "--deployment-id", "managed", "--ready-files"}
	if result := executeCLI(t, server, nil, managed...); result.code != exitOK {
		t.Fatal(result.stderr)
	}
	if result := executeCLI(t, server, nil, append(managed, "--media-ids", "video")...); result.code != exitUsage {
		t.Fatal("allowed widening a fixed grant")
	}
	for _, mode := range []string{"human", "json", "jsonl"} {
		list := executeCLI(t, server, nil, "--output", mode, "app-assets", "list")
		if list.code != exitOK || !strings.Contains(list.stdout, "audio") || strings.Contains(list.stdout, "must-not-print") {
			t.Fatal("unsafe or incomplete grant inventory", mode)
		}
	}
	if revoked := executeCLI(t, server, nil, "app-assets", "revoke", "grant"); revoked.code != exitOK {
		t.Fatal(revoked.stderr)
	}
}

func TestLoginWritesPrivateConfigWithoutEchoingToken(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cuelight", "config.json")
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := run(context.Background(), []string{
		"--config", configPath,
		"--allow-insecure-loopback",
		"login", "--server", server.URL, "--token", "login-secret",
	}, commandIO{
		stdin:      strings.NewReader(""),
		stdout:     &stdout,
		stderr:     &stderr,
		httpClient: server.Client(),
	})
	if code != exitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "login-secret") || strings.Contains(stderr.String(), "login-secret") {
		t.Fatalf("login echoed token: stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %04o", info.Mode().Perm())
	}
	config, err := operator.LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if config.Server != server.URL || config.Token != "login-secret" {
		t.Fatalf("config = %#v", config)
	}
}

func TestTokenlessCLISendsNoAuthorization(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if _, present := request.Header["Authorization"]; present {
			t.Errorf("token-less request carried Authorization: %q", request.Header.Get("Authorization"))
		}
		response.Header().Set("Content-Type", "application/json")
		fmt.Fprint(response, `{"items":[]}`)
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cuelight", "config.json")
	execute := func(args ...string) cliResult {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), append([]string{"--config", configPath, "--allow-insecure-loopback"}, args...), commandIO{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr, httpClient: server.Client()})
		return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
	}
	// --server alone works before any login.
	if result := execute("--server", server.URL, "node", "list"); result.code != exitOK {
		t.Fatalf("--server without config = %#v", result)
	}
	if result := execute("login", "--server", server.URL); result.code != exitOK {
		t.Fatalf("token-less login = %#v", result)
	}
	if result := execute("config"); result.code != exitOK || !strings.Contains(result.stdout, "Token: none") {
		t.Fatalf("config show = %#v", result)
	}
	if result := execute("node", "list"); result.code != exitOK {
		t.Fatalf("node list from token-less config = %#v", result)
	}
}

func TestMediaUploadCommandStreamsFile(t *testing.T) {
	content := []byte("media payload from disk")
	path := filepath.Join(t.TempDir(), "clip.bin")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	step := 0
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		step++
		switch step {
		case 1:
			if request.URL.Path != "/uploads" {
				t.Errorf("create path = %q", request.URL.Path)
			}
			response.Header().Set("Content-Type", "application/json")
			response.WriteHeader(http.StatusCreated)
			fmt.Fprintf(response, `{"id":"upload-1","length":%d,"offset":0,"state":"open"}`, len(content))
		case 2:
			if request.Method != http.MethodPatch || request.ContentLength != int64(len(content)) {
				t.Errorf("append = %s length %d", request.Method, request.ContentLength)
			}
			body, err := io.ReadAll(request.Body)
			if err != nil || !bytes.Equal(body, content) {
				t.Errorf("upload body = %q, err = %v", body, err)
			}
			response.Header().Set("Upload-Offset", fmt.Sprint(len(content)))
			response.WriteHeader(http.StatusNoContent)
		case 3:
			response.Header().Set("Content-Type", "application/json")
			response.WriteHeader(http.StatusCreated)
			fmt.Fprint(response, `{"id":"asset-1","name":"clip.bin","artifact":{"digest":"sha256:abc","size":23,"mediaType":"application/octet-stream"}}`)
		}
	}))
	defer server.Close()

	result := executeCLI(t, server, nil, "--json", "media", "upload", "--idempotency-key", "0123456789abcdef", path)
	if result.code != exitOK || step != 3 || !strings.Contains(result.stdout, `"digest": "sha256:abc"`) {
		t.Fatalf("result = %#v, step = %d", result, step)
	}
}

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func executeCLI(t *testing.T, server *httptest.Server, stdin io.Reader, args ...string) cliResult {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := operator.SaveConfig(configPath, operator.Config{Server: server.URL, Token: "operator-secret"}); err != nil {
		t.Fatal(err)
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	fullArgs := append([]string{"--config", configPath, "--allow-insecure-loopback"}, args...)
	code := run(context.Background(), fullArgs, commandIO{
		stdin:      stdin,
		stdout:     &stdout,
		stderr:     &stderr,
		httpClient: server.Client(),
	})
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestMediaListFollowsCursorsAndFiltersKind(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		if request.URL.Path != "/media" || query.Get("kind") != "web" {
			t.Errorf("request = %s", request.URL)
		}
		response.Header().Set("Content-Type", "application/json")
		if query.Get("cursor") == "" {
			fmt.Fprint(response, `{"items":[{"id":"m1","kind":"web","title":"Turf","url":"https://example.test/?a"}],"page":{"nextCursor":"c2","previousCursor":null,"hasMore":true}}`)
			return
		}
		if query.Get("cursor") != "c2" {
			t.Errorf("cursor = %q", query.Get("cursor"))
		}
		fmt.Fprint(response, `{"items":[{"id":"m2","kind":"file","title":"Clip","artifact":{"mediaType":"video/mp4"}}],"page":{"nextCursor":null,"previousCursor":"c1","hasMore":false}}`)
	}))
	defer server.Close()

	result := executeCLI(t, server, nil, "media", "list", "--kind", "web")
	if result.code != exitOK || !strings.Contains(result.stdout, "m1\tweb\tTurf\thttps://example.test/?a") || !strings.Contains(result.stdout, "m2\tfile\tClip\tvideo/mp4") {
		t.Fatalf("result = %#v", result)
	}
	limited := executeCLI(t, server, nil, "--output", "jsonl", "media", "list", "--kind", "web", "--limit", "1")
	if limited.code != exitOK || strings.Count(limited.stdout, "\n") != 1 {
		t.Fatalf("limited = %#v", limited)
	}
}

func TestMediaAddWebSendsAppAccess(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var input map[string]any
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if request.Method != http.MethodPost || request.URL.Path != "/media" || input["kind"] != "web" || input["appAccess"] != true {
			t.Errorf("request = %s %s %v", request.Method, request.URL.Path, input)
		}
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusCreated)
		fmt.Fprint(response, `{"id":"m1","kind":"web","appAccess":true}`)
	}))
	defer server.Close()

	result := executeCLI(t, server, nil, "media", "add-web", "--url", "https://example.test/", "--app-access")
	if result.code != exitOK {
		t.Fatalf("result = %#v", result)
	}
}

func TestPlaylistCreatePreservesItemOrder(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/playlists" || request.Header.Get("Idempotency-Key") != "key-1" {
			t.Errorf("request = %s %s key %q", request.Method, request.URL.Path, request.Header.Get("Idempotency-Key"))
		}
		var input operator.PlaylistInput
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		want := []operator.PlaylistItemInput{{MediaID: "web-b", Position: 1, DurationSeconds: 30}, {MediaID: "web-a", Position: 2, DurationSeconds: 600}}
		if input.Name != "Turf" || fmt.Sprint(input.Items) != fmt.Sprint(want) {
			t.Errorf("input = %#v", input)
		}
		response.Header().Set("Content-Type", "application/json")
		response.WriteHeader(http.StatusCreated)
		fmt.Fprint(response, `{"id":"p1","name":"Turf","version":1,"items":[{"mediaId":"web-b","position":1,"durationSeconds":30,"title":"B"}]}`)
	}))
	defer server.Close()

	result := executeCLI(t, server, nil, "playlist", "create", "--name", "Turf", "--item", "web-b:30", "--item", "web-a:600", "--idempotency-key", "key-1")
	if result.code != exitOK || !strings.Contains(result.stdout, "ID: p1") || !strings.Contains(result.stdout, "1\tweb-b\t30\tB") {
		t.Fatalf("result = %#v", result)
	}
	if bad := executeCLI(t, server, nil, "playlist", "create", "--name", "Turf", "--item", "web-b:soon"); bad.code != exitUsage {
		t.Fatalf("bad duration = %#v", bad)
	}
}

func TestPlaylistCreateSurfacesServerValidation(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/problem+json")
		response.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(response, `{"type":"about:blank","title":"Bad Request","status":400,"detail":"invalid argument: item 1 needs a positive durationSeconds"}`)
	}))
	defer server.Close()

	result := executeCLI(t, server, nil, "playlist", "create", "--name", "Turf", "--item", "web-a")
	if result.code != exitAPI || !strings.Contains(result.stderr, "item 1 needs a positive durationSeconds (HTTP 400)") {
		t.Fatalf("result = %#v", result)
	}
}

func TestPlaylistListAndShow(t *testing.T) {
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/playlists":
			fmt.Fprint(response, `{"items":[{"id":"p1","name":"Turf","version":2,"items":[{},{}]}],"page":{"nextCursor":null,"previousCursor":null,"hasMore":false}}`)
		case "/playlists/p1":
			fmt.Fprint(response, `{"id":"p1","name":"Turf","version":2,"items":[{"mediaId":"m1","position":1,"durationSeconds":45,"title":"One"}]}`)
		default:
			t.Errorf("path = %s", request.URL.Path)
		}
	}))
	defer server.Close()

	if list := executeCLI(t, server, nil, "playlist", "list"); list.code != exitOK || !strings.Contains(list.stdout, "p1\tTurf\t2\t2") {
		t.Fatalf("list = %#v", list)
	}
	if show := executeCLI(t, server, nil, "playlist", "show", "p1"); show.code != exitOK || !strings.Contains(show.stdout, "1\tm1\t45\tOne") {
		t.Fatalf("show = %#v", show)
	}
}

func TestHelpNeedsNoConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.json")
	cases := [][]string{
		{"media", "--help"},
		{"playlist", "-h"},
		{"token", "list", "--help"},
		{"node", "show", "-h"},
		{"media", "list", "--help"},
		{"media", "upload", "--help"},
		{"playlist", "create", "--help"},
		{"config", "show", "--help"},
		{"status", "--help"},
	}
	for groupName := range commandUsage {
		cases = append(cases, []string{groupName, "--help"})
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), append([]string{"--config", missing}, args...), commandIO{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr})
		if code != exitOK || !strings.Contains(stdout.String(), "usage") || stderr.Len() != 0 {
			t.Errorf("%v: code %d stdout %q stderr %q", args, code, stdout.String(), stderr.String())
		}
	}
	var stdout bytes.Buffer
	run(context.Background(), []string{"--config", missing, "playlist", "create", "--help"}, commandIO{stdout: &stdout, stderr: io.Discard})
	if !strings.Contains(stdout.String(), "-item") || !strings.Contains(stdout.String(), "-idempotency-key") {
		t.Fatalf("playlist create help = %q", stdout.String())
	}
}

func TestRemoteFlagsKeepScreenSettingsUnlessGiven(t *testing.T) {
	var body map[string]any
	server := newAPIServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodGet {
			fmt.Fprint(response, `{"id":"a","nodeId":"node-1","releaseId":"r","releaseDigest":"d","deliveryMode":"stream","expectedGeneration":2,"desiredGeneration":3,"remoteInput":true,"showQr":true}`)
			return
		}
		body = nil
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		response.WriteHeader(http.StatusCreated)
		fmt.Fprint(response, `{"mediaId":"media-1","releaseId":"r","releaseDigest":"d","deliveryMode":"stream","expectedGeneration":3,"desiredGeneration":4}`)
	}))
	defer server.Close()

	assign := []string{"assignment", "set", "--media-id", "media-1", "--expected-generation", "3", "--if-match", `"generation:3"`, "--idempotency-key", "0123456789abcdef"}
	play := []string{"play", "--media", "media-1", "--no-wait", "--idempotency-key", "0123456789abcdef"}
	for _, test := range []struct {
		name string
		args []string
		want map[string]any
	}{
		{name: "play keeps", args: play, want: map[string]any{}},
		{name: "play show-qr", args: append(append([]string{}, play...), "--show-qr"), want: map[string]any{"remoteInput": true, "showQr": true}},
		{name: "play no-remote", args: append(append([]string{}, play...), "--no-remote"), want: map[string]any{"remoteInput": false, "showQr": false}},
		{name: "assignment keeps", args: assign, want: map[string]any{}},
		{name: "assignment no-remote", args: append(append([]string{}, assign...), "--no-remote"), want: map[string]any{"remoteInput": false, "showQr": false}},
	} {
		result := executeCLI(t, server, nil, append(test.args, "node-1")...)
		if result.code != exitOK {
			t.Fatalf("%s: code = %d, stderr = %s", test.name, result.code, result.stderr)
		}
		for _, field := range []string{"remoteInput", "showQr"} {
			got, sent := body[field]
			want, expected := test.want[field]
			if sent != expected || got != want {
				t.Errorf("%s: %s = %v (sent %v), want %v (sent %v)", test.name, field, got, sent, want, expected)
			}
		}
	}
	if result := executeCLI(t, server, nil, append(play, "--no-remote", "--show-qr", "node-1")...); result.code != exitUsage {
		t.Fatalf("conflicting remote flags: code = %d", result.code)
	}
}
