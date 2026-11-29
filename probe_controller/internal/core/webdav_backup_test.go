package core

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

func TestWebDAVBackupUsesSharedArchiveAndRetention(t *testing.T) {
	remote := t.TempDir()
	dav := &webdav.Handler{Prefix: "/dav", FileSystem: webdav.Dir(remote), LockSystem: webdav.NewMemLS()}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "fixture" || pass != "webdav-test-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		dav.ServeHTTP(w, r)
	}))
	defer server.Close()

	oldStore := Store
	storePath := filepath.Join(t.TempDir(), "store.json")
	Store = NewDataStoreForTest(storePath)
	t.Cleanup(func() {
		backupAsyncMu.Lock()
		defer backupAsyncMu.Unlock()
		cancelGlobalTask(controllerBackupJobKey)
		backupAsyncPending, backupAsyncPendingSource = false, ""
		backupAutoScheduledAt, backupAutoScheduledPath = time.Time{}, ""
		Store = oldStore
	})
	source, local := t.TempDir(), t.TempDir()
	Store.Data[backupLocalDirStoreField] = local
	Store.Data[backupSourceDirsStoreField] = []string{source}
	Store.Data[backupWebDAVStoreField] = map[string]any{"enabled": true, "url": server.URL + "/dav/", "folder": "CloudHelper/主控", "username": "fixture", "password": "webdav-test-password"}
	if err := os.WriteFile(filepath.Join(source, "sample.txt"), []byte("backup content"), 0o600); err != nil {
		t.Fatal(err)
	}

	resp := httptest.NewRecorder()
	mngBackupTestHandler(resp, httptest.NewRequest(http.MethodPost, "/mng/api/backup/test?provider=webdav", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("WebDAV test returned %d: %s", resp.Code, resp.Body)
	}
	resp = httptest.NewRecorder()
	mngBackupStatusHandler(resp, httptest.NewRequest(http.MethodGet, "/mng/api/backup/status", nil))
	if !strings.Contains(resp.Body.String(), `"password_configured":true`) || strings.Contains(resp.Body.String(), "webdav-test-password") {
		t.Fatal("status should only report whether the WebDAV password is configured")
	}
	destination := filepath.Join(remote, "CloudHelper", "主控")
	for _, name := range []string{"controller-data-old.zip", "unrelated.zip"} {
		file := filepath.Join(destination, name)
		if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().AddDate(-2, 0, 0)
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := autoBackupControllerData(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Base(getControllerBackupRuntimeStatus().LastArchive)
	if !strings.HasPrefix(archive, backupArchivePrefix) {
		t.Fatalf("unexpected backup archive: %s", archive)
	}
	file, err := zip.OpenReader(filepath.Join(destination, archive))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if len(file.File) != 1 || file.File[0].Name != "sample.txt" {
		t.Fatalf("archive does not contain the configured source: %v", file.File)
	}
	localZIP, err := os.ReadFile(filepath.Join(local, archive))
	if err != nil {
		t.Fatal(err)
	}
	remoteZIP, err := os.ReadFile(filepath.Join(destination, archive))
	if err != nil || !bytes.Equal(localZIP, remoteZIP) {
		t.Fatalf("remote ZIP differs from the local archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destination, "controller-data-old.zip")); !os.IsNotExist(err) {
		t.Fatalf("expired backup was not pruned: %v", err)
	}
	entries, err := os.ReadDir(destination)
	if err != nil || len(entries) != 2 {
		t.Fatalf("wanted the archive and unrelated ZIP only: %v, %v", entries, err)
	}

	// Saving with the password field blank keeps the password for this endpoint.
	request, err := json.Marshal(mngBackupSettingsRequest{LocalDir: local, SourceDirs: []string{source}, WebDAV: &webDAVBackupSettings{
		Enabled: true, URL: server.URL + "/dav/", Username: "fixture", Folder: "CloudHelper/主控",
	}})
	if err != nil {
		t.Fatal(err)
	}
	resp = httptest.NewRecorder()
	mngBackupSettingsHandler(resp, httptest.NewRequest(http.MethodPost, "/mng/api/backup/settings", bytes.NewReader(request)))
	deadline := time.Now().Add(5 * time.Second)
	for {
		backupAsyncMu.Lock()
		running := backupAsyncRunning
		backupAsyncMu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backup started by the settings save did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"password_configured":true`) || strings.Contains(resp.Body.String(), "webdav-test-password") {
		t.Fatalf("unexpected result saving WebDAV settings: HTTP %d", resp.Code)
	}
	var persisted struct {
		WebDAV webDAVBackupSettings `json:"backup_webdav"`
	}
	data, err := os.ReadFile(storePath)
	if err != nil || json.Unmarshal(data, &persisted) != nil || !persisted.WebDAV.Enabled || persisted.WebDAV.Password != "webdav-test-password" {
		t.Fatalf("WebDAV settings were not persisted: %v", err)
	}
	if status := getControllerBackupRuntimeStatus(); status.LastStatus != "ok" {
		t.Fatalf("backup triggered by settings save failed: %s", status.LastError)
	}
	lastAutomatic := getControllerBackupRuntimeStatus().LastArchive
	triggerAutoBackupControllerDataAsync("probe_route_config_store_save")
	backupAsyncMu.Lock()
	startedAnother := backupAsyncRunning
	backupAsyncMu.Unlock()
	if startedAnother {
		t.Fatal("a second automatic backup started within 24 hours")
	}
	resp = httptest.NewRecorder()
	mngBackupRunHandler(resp, httptest.NewRequest(http.MethodPost, "/mng/api/backup/run", nil))
	if resp.Code != http.StatusAccepted {
		t.Fatalf("manual backup returned %d", resp.Code)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		backupAsyncMu.Lock()
		running := backupAsyncRunning
		backupAsyncMu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual backup did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status := getControllerBackupRuntimeStatus(); status.LastSource != "mng_manual" || status.LastStatus != "ok" || status.LastArchive == lastAutomatic {
		t.Fatalf("manual backup did not run during the automatic cooldown: %+v", status)
	}
}
