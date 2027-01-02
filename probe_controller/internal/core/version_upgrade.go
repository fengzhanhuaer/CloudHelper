package core

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

const (
	controllerVersionStoreField            = "controller_version"
	defaultReleaseRepo                     = "fengzhanhuaer/CloudHelper"
	controllerUpgradeVerifyOutputLimit     = 2048
	controllerUpgradeVerifyTimeoutGraceSec = 15
	controllerUpgradeWorkspaceDirName      = ".cloudhelper-upgrade"
	controllerUpgradeWorkspacePrefix       = "cloudhelper-upgrade-"
	controllerUpgradeWorkspaceStaleTTL     = 24 * time.Hour
)

var BuildVersion = "dev"

type adminVersionResponse struct {
	CurrentVersion   string `json:"current_version"`
	LatestVersion    string `json:"latest_version,omitempty"`
	ReleaseRepo      string `json:"release_repo"`
	UpgradeAvailable bool   `json:"upgrade_available"`
	Message          string `json:"message,omitempty"`
}

type adminUpgradeResponse struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Updated        bool   `json:"updated"`
	AssetName      string `json:"asset_name,omitempty"`
	Message        string `json:"message"`
}

type adminUpgradeProgressResponse struct {
	Active          bool   `json:"active"`
	Phase           string `json:"phase"`
	Percent         int    `json:"percent"`
	Message         string `json:"message"`
	DownloadedBytes int64  `json:"downloaded_bytes,omitempty"`
	TotalBytes      int64  `json:"total_bytes,omitempty"`
	SpeedBPS        int64  `json:"speed_bps,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
}

var controllerUpgradeProgressState = struct {
	mu   sync.RWMutex
	data adminUpgradeProgressResponse
}{}

var controllerUpgradeTaskState = struct {
	mu      sync.Mutex
	running bool
}{}

type githubReleaseAsset struct {
	Digest             string `json:"digest,omitempty"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName     string               `json:"tag_name"`
	Name        string               `json:"name"`
	HTMLURL     string               `json:"html_url"`
	PublishedAt string               `json:"published_at"`
	Assets      []githubReleaseAsset `json:"assets"`
}

func AdminVersionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, err := extractBearerToken(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	if !IsTokenValid(token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired session token"})
		return
	}

	repo := releaseRepo()
	current := currentControllerVersion()
	resp := adminVersionResponse{
		CurrentVersion: current,
		ReleaseRepo:    repo,
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	release, err := fetchLatestRelease(ctx, repo)
	if err != nil {
		resp.Message = fmt.Sprintf("failed to query latest release: %v", err)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	resp.LatestVersion = strings.TrimSpace(release.TagName)
	resp.UpgradeAvailable = normalizeVersion(current) != normalizeVersion(resp.LatestVersion)
	writeJSON(w, http.StatusOK, resp)
}

func AdminUpgradeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, err := extractBearerToken(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	if !IsTokenValid(token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired session token"})
		return
	}

	result, err := triggerControllerUpgradeTask()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error":           err.Error(),
			"current_version": result.CurrentVersion,
			"latest_version":  result.LatestVersion,
		})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func triggerControllerUpgradeTask() (adminUpgradeResponse, error) {
	controllerUpgradeTaskState.mu.Lock()
	if controllerUpgradeTaskState.running {
		controllerUpgradeTaskState.mu.Unlock()
		current := currentControllerVersion()
		return adminUpgradeResponse{CurrentVersion: current, LatestVersion: "", Updated: false, Message: "upgrade already running"}, nil
	}
	controllerUpgradeTaskState.running = true
	controllerUpgradeTaskState.mu.Unlock()

	current := currentControllerVersion()
	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "prepare", Percent: 2, Message: "准备升级"})

	go func() {
		defer func() {
			controllerUpgradeTaskState.mu.Lock()
			controllerUpgradeTaskState.running = false
			controllerUpgradeTaskState.mu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		result, err := performControllerUpgrade(ctx)
		if err != nil {
			setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: false, Phase: "failed", Percent: 0, Message: "升级失败"})
			log.Printf("controller upgrade failed: %v", err)
			return
		}

		setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: false, Phase: "done", Percent: 100, Message: result.Message})
		if result.Updated && shouldAutoRestartAfterUpgrade() {
			go func() {
				time.Sleep(1200 * time.Millisecond)
				log.Printf("upgrade complete, restarting process to activate %s", result.LatestVersion)
				os.Exit(0)
			}()
		}
	}()

	return adminUpgradeResponse{
		CurrentVersion: current,
		LatestVersion:  "",
		Updated:        false,
		Message:        "upgrade task started",
	}, nil
}

func AdminUpgradeProgressHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, getControllerUpgradeProgress())
}

func shouldAutoRestartAfterUpgrade() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("CLOUDHELPER_UPGRADE_AUTO_RESTART")))
	if v == "0" || v == "false" || v == "no" {
		return false
	}
	return true
}

func performControllerUpgrade(ctx context.Context) (adminUpgradeResponse, error) {
	repo := releaseRepo()
	current := currentControllerVersion()
	result := adminUpgradeResponse{CurrentVersion: current}

	release, err := fetchLatestRelease(ctx, repo)
	if err != nil {
		return result, fmt.Errorf("fetch latest release failed: %w", err)
	}

	latest := strings.TrimSpace(release.TagName)
	if latest == "" {
		return result, errors.New("latest release tag is empty")
	}
	result.LatestVersion = latest

	if normalizeVersion(current) == normalizeVersion(latest) {
		result.Updated = false
		result.Message = "already on latest version"
		setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: false, Phase: "done", Percent: 100, Message: "已是最新版本"})
		return result, nil
	}

	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "select_asset", Percent: 15, Message: "选择升级包"})
	asset, err := pickControllerAsset(release.Assets)
	if err != nil {
		return result, err
	}
	result.AssetName = asset.Name

	tmpDir, err := createControllerUpgradeWorkspace()
	if err != nil {
		return result, err
	}
	defer cleanupControllerUpgradeWorkspace(tmpDir)

	assetFile := filepath.Join(tmpDir, asset.Name)
	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "download", Percent: 20, Message: "下载升级包"})
	if err := downloadReleaseAsset(ctx, asset.BrowserDownloadURL, assetFile, func(downloaded, total, speedBPS int64) {
		setControllerDownloadProgress(downloaded, total, speedBPS)
	}); err != nil {
		return result, err
	}

	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "extract", Percent: 80, Message: "解压升级包"})
	binaryPath, err := extractControllerBinary(assetFile, asset.Name, tmpDir)
	if err != nil {
		return result, err
	}
	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "verify", Percent: 88, Message: "验证新版本稳定性"})
	if err := verifyControllerCandidateRuntime(ctx, binaryPath); err != nil {
		return result, err
	}

	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "replace", Percent: 92, Message: "替换程序文件"})
	if err := replaceCurrentExecutable(binaryPath); err != nil {
		return result, err
	}
	if err := persistControllerVersion(latest); err != nil {
		log.Printf("warning: failed to persist upgraded controller version %s: %v", latest, err)
	}

	result.Updated = true
	result.Message = "upgrade completed; service will restart"
	setControllerUpgradeProgress(adminUpgradeProgressResponse{Active: true, Phase: "done", Percent: 100, Message: "升级完成，服务即将重启"})
	return result, nil
}

func persistControllerVersion(version string) error {
	if Store == nil {
		return nil
	}
	Store.mu.Lock()
	Store.Data[controllerVersionStoreField] = strings.TrimSpace(version)
	Store.mu.Unlock()
	return Store.Save()
}

func currentControllerVersion() string {
	if v := strings.TrimSpace(os.Getenv("CLOUDHELPER_VERSION")); v != "" {
		return v
	}

	if Store != nil {
		Store.mu.RLock()
		raw, _ := Store.Data[controllerVersionStoreField].(string)
		Store.mu.RUnlock()
		if strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
	}

	for _, p := range versionFileCandidates() {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v
		}
	}

	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}

	if v := strings.TrimSpace(BuildVersion); v != "" && v != "(devel)" && !strings.EqualFold(v, "dev") {
		return v
	}
	return "dev"
}

func versionFileCandidates() []string {
	candidates := []string{
		filepath.Join(".", "version"),
		filepath.Join("..", "version"),
		filepath.Join("..", "..", "version"),
	}

	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "version"),
			filepath.Join(dir, "..", "version"),
		)
	}
	return candidates
}

func releaseRepo() string {
	if v := strings.TrimSpace(os.Getenv("CLOUDHELPER_RELEASE_REPO")); v != "" {
		return v
	}
	return defaultReleaseRepo
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.TrimPrefix(v, "v")
	if idx := strings.LastIndex(v, "("); idx >= 0 && strings.HasSuffix(v, ")") {
		v = strings.TrimSpace(v[:idx])
	}
	return v
}

func fetchLatestRelease(ctx context.Context, repo string) (githubRelease, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return githubRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cloudhelper-probe-controller")
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return githubRelease{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return githubRelease{}, fmt.Errorf("github api status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return githubRelease{}, err
	}
	return release, nil
}

func pickControllerAsset(assets []githubReleaseAsset) (githubReleaseAsset, error) {
	if len(assets) == 0 {
		return githubReleaseAsset{}, errors.New("no release assets found")
	}

	if exact := strings.TrimSpace(os.Getenv("CLOUDHELPER_CONTROLLER_ASSET_NAME")); exact != "" {
		for _, a := range assets {
			if a.Name == exact {
				return a, nil
			}
		}
		return githubReleaseAsset{}, fmt.Errorf("asset %q not found in release", exact)
	}

	goos := strings.ToLower(runtime.GOOS)
	archKeys := []string{strings.ToLower(runtime.GOARCH)}
	if runtime.GOARCH == "amd64" {
		archKeys = append(archKeys, "x86_64")
	}
	if runtime.GOARCH == "arm64" {
		archKeys = append(archKeys, "aarch64")
	}

	isControllerAsset := func(name string) bool {
		n := strings.ToLower(name)
		return strings.Contains(n, "probe-controller") || strings.Contains(n, "probe_controller")
	}

	containsAny := func(s string, keys []string) bool {
		for _, k := range keys {
			if strings.Contains(s, k) {
				return true
			}
		}
		return false
	}

	for _, a := range assets {
		n := strings.ToLower(a.Name)
		if isControllerAsset(n) && strings.Contains(n, goos) && containsAny(n, archKeys) {
			return a, nil
		}
	}
	for _, a := range assets {
		n := strings.ToLower(a.Name)
		if isControllerAsset(n) && strings.Contains(n, goos) {
			return a, nil
		}
	}
	for _, a := range assets {
		n := strings.ToLower(a.Name)
		if isControllerAsset(n) {
			return a, nil
		}
	}

	return githubReleaseAsset{}, errors.New("no matching probe_controller asset in release")
}

func downloadReleaseAsset(ctx context.Context, url, outputPath string, onProgress func(downloaded, total, speedBPS int64)) error {
	partPath := outputPath + ".part"
	resumeOffset := int64(0)
	if st, err := os.Stat(partPath); err == nil && st.Mode().IsRegular() {
		resumeOffset = st.Size()
	}

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("User-Agent", "cloudhelper-probe-controller")
		if resumeOffset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeOffset))
		}
		if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			resp.Body.Close()
			if err := os.Rename(partPath, outputPath); err == nil {
				return nil
			}
			resumeOffset = 0
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return fmt.Errorf("asset download failed: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		truncate := resumeOffset == 0 || resp.StatusCode == http.StatusOK
		flags := os.O_CREATE | os.O_WRONLY
		if truncate {
			flags |= os.O_TRUNC
		} else {
			flags |= os.O_APPEND
		}
		f, err := os.OpenFile(partPath, flags, 0o644)
		if err != nil {
			resp.Body.Close()
			return err
		}

		total := resp.ContentLength
		if total >= 0 && resp.StatusCode == http.StatusPartialContent && resumeOffset > 0 {
			total += resumeOffset
		}
		baseWritten := resumeOffset
		if truncate {
			baseWritten = 0
			if resumeOffset > 0 && resp.StatusCode == http.StatusOK {
				resumeOffset = 0
			}
		}
		start := time.Now()
		var wrappedProgress func(downloaded, total int64)
		if onProgress != nil {
			wrappedProgress = func(downloaded, total int64) {
				speed := int64(0)
				if elapsed := time.Since(start).Seconds(); elapsed > 0 {
					speed = int64(float64(downloaded) / elapsed)
				}
				onProgress(baseWritten+downloaded, total, speed)
			}
		}
		written, copyErr := copyWithProgress(f, resp.Body, total, wrappedProgress)
		closeErr := f.Close()
		resp.Body.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		finalSize := baseWritten + written
		if total >= 0 && finalSize < total {
			resumeOffset = finalSize
			continue
		}
		if err := os.Rename(partPath, outputPath); err != nil {
			return err
		}
		return nil
	}
}

func copyWithProgress(dst io.Writer, src io.Reader, total int64, onProgress func(downloaded, total int64)) (int64, error) {
	buf := make([]byte, 32*1024)
	var written int64
	lastEmit := time.Now()
	for {
		n, err := src.Read(buf)
		if n > 0 {
			wn, werr := dst.Write(buf[:n])
			written += int64(wn)
			if onProgress != nil {
				now := time.Now()
				if now.Sub(lastEmit) > 200*time.Millisecond || err == io.EOF {
					onProgress(written, total)
					lastEmit = now
				}
			}
			if werr != nil {
				return written, werr
			}
			if wn != n {
				return written, io.ErrShortWrite
			}
		}
		if err != nil {
			if err == io.EOF {
				if onProgress != nil {
					onProgress(written, total)
				}
				return written, nil
			}
			return written, err
		}
	}
}

func setControllerDownloadProgress(downloaded, total, speedBPS int64) {
	percent := 20
	if total > 0 {
		span := int(float64(downloaded) / float64(total) * 55.0)
		if span < 0 {
			span = 0
		}
		if span > 55 {
			span = 55
		}
		percent = 20 + span
	}
	msg := "下载升级包中"
	if total > 0 {
		msg = fmt.Sprintf("下载升级包中 %s / %s (%d%%)，%s/s", formatControllerUpgradeBytes(downloaded), formatControllerUpgradeBytes(total), int(float64(downloaded)*100.0/float64(total)), formatControllerUpgradeBytes(speedBPS))
	} else if downloaded > 0 {
		msg = fmt.Sprintf("下载升级包中 %s，%s/s", formatControllerUpgradeBytes(downloaded), formatControllerUpgradeBytes(speedBPS))
	}
	setControllerUpgradeProgress(adminUpgradeProgressResponse{
		Active:          true,
		Phase:           "download",
		Percent:         percent,
		Message:         msg,
		DownloadedBytes: downloaded,
		TotalBytes:      total,
		SpeedBPS:        speedBPS,
	})
}

func setControllerUpgradeProgress(progress adminUpgradeProgressResponse) {
	if progress.Percent < 0 {
		progress.Percent = 0
	}
	if progress.Percent > 100 {
		progress.Percent = 100
	}
	if strings.TrimSpace(progress.UpdatedAt) == "" {
		progress.UpdatedAt = time.Now().Format(time.RFC3339)
	}
	controllerUpgradeProgressState.mu.Lock()
	controllerUpgradeProgressState.data = progress
	controllerUpgradeProgressState.mu.Unlock()
}

func formatControllerUpgradeBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, suffix := range []string{"KB", "MB", "GB"} {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%.1f TB", value/unit)
}

func getControllerUpgradeProgress() adminUpgradeProgressResponse {
	controllerUpgradeProgressState.mu.RLock()
	defer controllerUpgradeProgressState.mu.RUnlock()
	return controllerUpgradeProgressState.data
}

func extractControllerBinary(assetFile, assetName, workDir string) (string, error) {
	extractDir := filepath.Join(workDir, "extract")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", err
	}

	lower := strings.ToLower(assetName)
	switch {
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		if err := extractTarGz(assetFile, extractDir); err != nil {
			return "", err
		}
	case strings.HasSuffix(lower, ".zip"):
		if err := extractZip(assetFile, extractDir); err != nil {
			return "", err
		}
	default:
		dst := filepath.Join(extractDir, filepath.Base(assetName))
		if err := copyFile(assetFile, dst, 0o755); err != nil {
			return "", err
		}
	}

	candidate, err := findControllerBinaryCandidate(extractDir)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(candidate, 0o755); err != nil {
		return "", err
	}
	return candidate, nil
}

func extractTarGz(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(dst, hdr.Name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := fs.FileMode(hdr.Mode)
			if mode == 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

func extractZip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		target, err := safeJoin(dst, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode()
		if mode == 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			rc.Close()
			out.Close()
			return err
		}
		rc.Close()
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}

func safeJoin(base, unsafePath string) (string, error) {
	clean := filepath.Clean(unsafePath)
	if strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("invalid archive path: %s", unsafePath)
	}
	joined := filepath.Join(base, clean)
	if !strings.HasPrefix(joined, filepath.Clean(base)+string(os.PathSeparator)) && filepath.Clean(joined) != filepath.Clean(base) {
		return "", fmt.Errorf("invalid archive path: %s", unsafePath)
	}
	return joined, nil
}

func findControllerBinaryCandidate(root string) (string, error) {
	candidates := []string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.HasSuffix(name, ".exe") {
			return nil
		}
		if strings.Contains(name, "probe_controller") || strings.Contains(name, "probe-controller") {
			candidates = append(candidates, path)
			return nil
		}

		if info, statErr := d.Info(); statErr == nil && info.Mode()&0o111 != 0 {
			candidates = append(candidates, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(candidates) == 0 {
		return "", errors.New("no executable binary found in downloaded asset")
	}

	// Prefer canonical binary names first.
	for _, p := range candidates {
		n := strings.ToLower(filepath.Base(p))
		if n == "probe_controller" || n == "probe-controller" {
			return p, nil
		}
	}
	return candidates[0], nil
}

func replaceCurrentExecutable(newBinary string) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && strings.TrimSpace(resolved) != "" {
		exePath = resolved
	}

	mode := fs.FileMode(0o755)
	if st, err := os.Stat(exePath); err == nil {
		mode = st.Mode().Perm()
		if mode == 0 {
			mode = 0o755
		}
	}

	tmpPath := exePath + ".new"
	if err := copyFile(newBinary, tmpPath, mode); err != nil {
		return err
	}

	backupPath := fmt.Sprintf("%s.bak.%d", exePath, time.Now().Unix())
	if err := os.Rename(exePath, backupPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("backup current binary failed: %w", err)
	}
	if err := os.Rename(tmpPath, exePath); err != nil {
		_ = os.Rename(backupPath, exePath)
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace binary failed: %w", err)
	}
	return nil
}

func verifyControllerCandidateRuntime(parent context.Context, binaryPath string) error {
	candidate := strings.TrimSpace(binaryPath)
	if candidate == "" {
		return fmt.Errorf("candidate binary path is empty")
	}

	verifySec := normalizeControllerUpgradeVerifyDurationSec(defaultControllerUpgradeVerifyDurationSec)
	timeout := time.Duration(verifySec+controllerUpgradeVerifyTimeoutGraceSec) * time.Second
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	args := []string{
		"--upgrade-verify",
		fmt.Sprintf("--upgrade-verify-duration=%d", verifySec),
	}
	cmd := exec.CommandContext(ctx, candidate, args...)
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	outputText := trimControllerUpgradeVerifyOutputForLog(output, controllerUpgradeVerifyOutputLimit)

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("controller candidate verify timeout after %s", timeout)
	}
	if err != nil {
		if outputText != "" {
			return fmt.Errorf("controller candidate verify failed: %w; output=%s", err, outputText)
		}
		return fmt.Errorf("controller candidate verify failed: %w", err)
	}
	if outputText != "" {
		log.Printf("controller upgrade candidate verify output: %s", strings.ReplaceAll(outputText, "\n", " | "))
	}
	return nil
}

func trimControllerUpgradeVerifyOutputForLog(raw []byte, limit int) string {
	if limit <= 0 {
		limit = controllerUpgradeVerifyOutputLimit
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return ""
	}
	if len(text) <= limit {
		return text
	}
	if limit <= 3 {
		return text[:limit]
	}
	return text[:limit-3] + "..."
}

func cleanupControllerStaleExecutables() error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && strings.TrimSpace(resolved) != "" {
		exePath = resolved
	}

	dir := filepath.Dir(exePath)
	base := filepath.Base(exePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}

	var firstErr error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name != base+".new" && name != base+".bak" && !strings.HasPrefix(name, base+".bak.") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func createControllerUpgradeWorkspace() (string, error) {
	baseDir := os.TempDir()
	if preferred, err := controllerUpgradeWorkspaceBaseDir(); err == nil && strings.TrimSpace(preferred) != "" {
		baseDir = preferred
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return "", err
	}
	cleanupControllerStaleUpgradeWorkspaces(baseDir)
	return os.MkdirTemp(baseDir, controllerUpgradeWorkspacePrefix+"*")
}

func controllerUpgradeWorkspaceBaseDir() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && strings.TrimSpace(resolved) != "" {
		exePath = resolved
	}
	return filepath.Join(filepath.Dir(exePath), controllerUpgradeWorkspaceDirName), nil
}

func cleanupControllerStaleUpgradeWorkspaces(baseDir string) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name())
		if !strings.HasPrefix(name, controllerUpgradeWorkspacePrefix) {
			continue
		}
		fullPath := filepath.Join(baseDir, name)
		info, infoErr := entry.Info()
		if infoErr == nil {
			if now.Sub(info.ModTime()) < controllerUpgradeWorkspaceStaleTTL {
				continue
			}
		}
		_ = os.RemoveAll(fullPath)
	}
}

func cleanupControllerUpgradeWorkspace(workDir string) {
	cleanPath := strings.TrimSpace(workDir)
	if cleanPath == "" {
		return
	}
	if err := os.RemoveAll(cleanPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("controller upgrade cleanup warning: workspace=%s err=%v", cleanPath, err)
	}
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return nil
}
