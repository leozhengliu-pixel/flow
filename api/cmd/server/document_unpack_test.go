package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/publicapi"
	"flow/api/internal/store"
	"github.com/Deln0r/ygo"
)

func TestScaleDocumentUnpackPreviousBinary(t *testing.T) {
	current := os.Getenv("DOCUMENT_UNPACK_CURRENT_BINARY")
	previous := os.Getenv("DOCUMENT_UNPACK_PREVIOUS_BINARY")
	if current == "" || previous == "" {
		t.Skip("set both DOCUMENT_UNPACK binary paths to test a stopped database against the previous release")
	}
	config := metadataPrepareDatabase(t)
	dir := t.TempDir()
	legacy := filepath.Join(dir, "legacy.yaml")
	disabled := filepath.Join(dir, "disabled.yaml")
	enabled := filepath.Join(dir, "enabled.yaml")
	for file, setting := range map[string]string{legacy: "", disabled: "false", enabled: "true"} {
		yaml := documentBinaryTestYAML(setting)
		if err := os.WriteFile(file, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
	}
	setDocumentBinaryTestEnvironment(t, config, dir)
	command := func(action, file string, want int) (store.DocumentUnpackReport, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), current, "documents", action, "--config", file)
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, err := cmd.Output()
		if exit := new(exec.ExitError); errors.As(err, &exit) && exit.ExitCode() == want {
			err = nil
		} else if err == nil && want != 0 {
			err = fmt.Errorf("unexpected successful exit")
		}
		if err != nil {
			t.Fatalf("documents %s, want exit %d: %v: %.1000s", action, want, err, stderr.String())
		}
		var report store.DocumentUnpackReport
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatalf("decode documents %s report: %v", action, err)
		}
		return report, stderr.String()
	}
	base, stop, _ := startDocumentUnpackAPI(t, current, dir, enabled)
	client, _ := verifiedAuthClient(t, base, "Downgrade owner", idgen.New("downgrade-")+"@example.test")
	client.Timeout = 2 * time.Minute
	created := documentUnpackRequest[domain.Bootstrap](t, client, http.MethodPost, base+"/api/workspaces", "", map[string]any{
		"name": "Downgrade test", "urlKey": idgen.New("downgrade-"), "region": "us", "tutorial": false,
	}, http.StatusCreated)
	workspace := created.Workspace.URLKey
	var fixtures []documentUnpackFixture
	for _, size := range []int{50_000, 1_200_000, 24_000_000} {
		t.Logf("Packing and recording %d Markdown bytes", size)
		fixtures = append(fixtures, seedDocumentUnpackFixture(t, client, base, workspace, size))
	}
	stop()

	report, warning := command("check", disabled, 1)
	if report.PendingCheckpoints || report.PackedRecords < 2 || report.ConvertedRecords != 0 ||
		!strings.Contains(warning, "flow-api documents unpack") {
		t.Fatalf("pre-downgrade check: %+v", report)
	}
	_, stop, log := startDocumentUnpackAPI(t, current, dir, disabled)
	stop()
	if raw, err := os.ReadFile(log); err != nil || !bytes.Contains(raw, []byte("flow-api documents unpack")) {
		t.Fatalf("disabled startup missed packed-document warning: %v", err)
	}

	// Reproduce the old binary's HTTP 200 with incomplete content before
	// running the converter on the same database.
	base, stop, _ = startDocumentUnpackAPI(t, previous, dir, legacy)
	old := documentUnpackRequest[documentUnpackBody](t, client, http.MethodGet,
		base+fixtures[1].path+"?history=summary", workspace, nil, http.StatusOK)
	if utf8.RuneCountInString(old.Content) != 20_000 || len(old.Data) != 0 || old.State != "" {
		t.Fatalf("expected the previous binary to see only the search prefix, got %d bytes", len(old.Content))
	}
	stop()
	t.Logf("Previous binary returned HTTP 200 with %d Markdown characters before conversion", utf8.RuneCountInString(old.Content))

	report, progress := command("unpack", disabled, 0)
	if report.ConvertedRecords < 2 || report.PackedRecords != report.ConvertedRecords ||
		!strings.Contains(progress, "records converted") {
		t.Fatalf("unpack report: %+v", report)
	}
	for _, operation := range []string{"unpack", "check"} {
		if again, _ := command(operation, disabled, 0); again != (store.DocumentUnpackReport{}) {
			t.Fatalf("repeated %s: %+v", operation, again)
		}
	}

	base, stop, _ = startDocumentUnpackAPI(t, previous, dir, legacy)
	defer stop()
	for _, fixture := range fixtures {
		body := documentUnpackRequest[documentUnpackBody](t, client, http.MethodGet,
			base+fixture.path, workspace, nil, http.StatusOK)
		if body.digest() != fixture.current || len(body.History) != len(fixture.history) {
			t.Fatalf("after downgrade %d bytes: current body or revision count changed", fixture.size)
		}
		for i, revision := range body.History {
			if revision.ID != fixture.history[i].ID {
				t.Fatalf("after downgrade %d bytes: revision order or identity changed", fixture.size)
			}
			if revision.digest() != fixture.history[i].body {
				t.Fatalf("after downgrade %d bytes: revision %d lost a body field", fixture.size, i)
			}
		}
	}
}

func documentBinaryTestYAML(checkpoints string) string {
	yaml := "server:\n  documents:\n    requestBodyMaxBytes: 134217728\n"
	if checkpoints != "" {
		yaml += "    checkpoints: " + checkpoints + "\n"
	}
	return yaml
}

func setDocumentBinaryTestEnvironment(t *testing.T, config store.DatabaseConfig, dir string) {
	t.Helper()
	for key, value := range map[string]string{
		"FLOW_DATABASE_DRIVER": config.Driver, "FLOW_DATABASE_URL": config.URL, "FLOW_DATABASE_PATH": config.Path,
		"FLOW_AUTH_DISABLED": "false", "FLOW_DEV_AUTH_TOKENS": "true",
		"FLOW_BOUNDED_METADATA": "on", "FLOW_RECORD_HYDRATION": "on", "FLOW_RECORD_JOURNAL": "on",
		"FLOW_METADATA_WORK_BYTES": "3221225472", "FLOW_WORKSPACE_STATE_MAX_BYTES": "536870912",
		"FLOW_DATABASE_MAX_TRANSACTION_BYTES": "1073741824", "FLOW_DOCUMENT_RECORDS": "off",
		"FLOW_STORAGE_DRIVER": "local", "FLOW_STORAGE_LOCAL_PATH": filepath.Join(dir, "uploads"),
	} {
		t.Setenv(key, value)
	}
}

type documentUnpackBody struct {
	ID      string               `json:"id"`
	Content string               `json:"content"`
	Data    json.RawMessage      `json:"contentData"`
	State   string               `json:"contentState"`
	History []documentUnpackBody `json:"revisions"`
}

func (b documentUnpackBody) digest() [3][32]byte {
	return [3][32]byte{sha256.Sum256([]byte(b.Content)), sha256.Sum256(b.Data), sha256.Sum256([]byte(b.State))}
}

type documentUnpackFixture struct {
	size    int
	path    string
	current [3][32]byte
	history []documentUnpackRevision
}

type documentUnpackRevision struct {
	ID   string
	body [3][32]byte
}

func seedDocumentUnpackFixture(t *testing.T, client *http.Client, base, workspace string, size int) documentUnpackFixture {
	t.Helper()
	path, patch, original := createDocumentUnpackFixture(t, client, base, workspace, size)
	receipt := documentUnpackRequest[publicapi.DocumentSnapshotReceipt](t, client, http.MethodPatch, base+path+"/checkpoint", workspace, patch, http.StatusAccepted)
	if receipt.Receipt == "" {
		t.Fatal("no acknowledged checkpoint")
	}
	body := documentUnpackRequest[documentUnpackBody](t, client, http.MethodGet, base+path, workspace, nil, http.StatusOK)
	splice := patch.SnapshotDelta.Content
	text := original.Content
	if body.Content != text[:splice.Offset]+splice.Insert+text[splice.Offset:] || len(body.Data) == 0 || body.State == "" || len(body.History) != 2 {
		t.Fatalf("fixture %d bytes did not fold intact", size)
	}
	fixture := documentUnpackFixture{size: size, path: path, current: body.digest()}
	for _, revision := range body.History {
		fixture.history = append(fixture.history, documentUnpackRevision{ID: revision.ID, body: revision.digest()})
	}
	if fixture.history[0].body == fixture.history[1].body || fixture.history[1].body != original.digest() {
		t.Fatalf("fixture %d bytes lost its original restore point", size)
	}
	return fixture
}

func createDocumentUnpackFixture(t *testing.T, client *http.Client, base, workspace string, size int) (string, documentInput, documentUnpackBody) {
	t.Helper()
	const sample = "Flow document \u8ba1\u5212 paragraph words "
	text := strings.Repeat(sample, size/len(sample)) + strings.Repeat("a", size%len(sample))
	doc := ygo.NewDoc()
	ytext := checkpointTestParagraph(doc)
	edit := func(offset uint64, insert string) {
		t.Helper()
		tx := doc.WriteTxn()
		err := ytext.Insert(tx, offset, insert)
		tx.Commit()
		if err != nil {
			t.Fatal(err)
		}
	}
	edit(0, text)
	state := base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(doc))
	data, err := json.Marshal(checkpointHTTPRich(text))
	if err != nil {
		t.Fatal(err)
	}
	original := documentUnpackBody{Content: text, Data: data, State: state}
	digest := original.digest()
	created := documentUnpackRequest[struct {
		ID             string `json:"id"`
		Version        int64  `json:"version"`
		ContentVersion int64  `json:"contentVersion"`
	}](t, client, http.MethodPost, base+"/api/documents?history=summary", workspace, map[string]any{
		"title": fmt.Sprintf("Downgrade %d", size), "content": text, "contentData": json.RawMessage(data), "contentState": state,
	}, http.StatusCreated)
	vector := ygo.EncodeStateVector(doc)
	const offset, insert = len("Flow"), " edited"
	edit(uint64(offset), insert)
	update, err := ygo.EncodeDiff(doc, vector)
	if err != nil {
		t.Fatal(err)
	}
	return "/api/documents/" + created.ID, documentInput{
		ExpectedVersion: &created.Version, ExpectedContentVersion: &created.ContentVersion,
		SnapshotDelta: &domain.DocumentSnapshotDelta{
			Content:     &domain.DocumentSplice{Offset: offset, Insert: insert},
			Data:        &domain.DocumentSplice{Offset: bytes.Index(data, []byte("Flow")) + offset, Insert: insert},
			DataBase:    hex.EncodeToString(digest[1][:]),
			StateUpdate: base64.StdEncoding.EncodeToString(update),
		},
	}, original
}

func documentUnpackRequest[T any](t *testing.T, client *http.Client, method, target, workspace string, input any, want int, retryWhileUnavailable ...int) T {
	t.Helper()
	var raw []byte
	if input != nil {
		var err error
		raw, err = json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
	}
	for attempt := 0; ; attempt++ {
		request, err := http.NewRequestWithContext(t.Context(), method, target, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Workspace-Key", workspace)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		// Startup workers may advance the workspace stamp during validation.
		// Retry the fixture with the same document version and delta.
		conflict := response.StatusCode == http.StatusConflict && method == http.MethodPatch && want == http.StatusAccepted
		if conflict && attempt < 3 || slices.Contains(retryWhileUnavailable, response.StatusCode) && attempt < 30 {
			response.Body.Close()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			detail, _ := io.ReadAll(io.LimitReader(response.Body, 512))
			t.Fatalf("%s %s: status %d, want %d: %s", method, request.URL.Path, response.StatusCode, want, detail)
		}
		var result T
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func startDocumentUnpackAPI(t *testing.T, binary, dir, config string) (string, func(), string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	log, err := os.CreateTemp(dir, "api-*.log")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "--config", config)
	cmd.Env = append(os.Environ(), "FLOW_HTTP_ADDR="+address)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	err = cmd.Start()
	log.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	t.Cleanup(stop)
	base := "http://" + address
	client := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); {
		if res, err := client.Get(base + "/api/health"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return base, stop, log.Name()
			}
		}
		select {
		case <-done:
			t.Fatalf("API exited during startup, see %s", log.Name())
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatalf("API startup timed out, see %s", log.Name())
	return "", nil, ""
}
