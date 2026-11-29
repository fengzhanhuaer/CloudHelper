package core

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultBackupWebDAVFolder = "CloudHelper/controller"
const webDAVBackupPropertiesQuery = `<propfind xmlns="DAV:"><prop><resourcetype/><getlastmodified/></prop></propfind>`

var webDAVBackupHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func normalizeWebDAVBackupFolder(raw string) (string, error) {
	folder := strings.Trim(strings.TrimSpace(raw), "/")
	if folder == "" {
		return defaultBackupWebDAVFolder, nil
	}
	for _, part := range strings.Split(folder, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\\r\n\x00") {
			return "", errors.New("WebDAV folder must contain valid directory names")
		}
	}
	return folder, nil
}

func parseWebDAVBackupURL(settings webDAVBackupSettings) (url.URL, error) {
	endpoint, err := url.Parse(settings.URL)
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return url.URL{}, errors.New("WebDAV URL must be an HTTP or HTTPS address without credentials, query or fragment")
	}
	if strings.Contains(settings.Username, ":") || (settings.Username == "" && settings.Password != "") {
		return url.URL{}, errors.New("WebDAV username is invalid")
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/"
	endpoint.RawPath = ""
	return *endpoint, nil
}

func webDAVBackupChild(parent url.URL, name string) url.URL {
	parent.Path += name
	return parent
}

func webDAVBackupRequest(ctx context.Context, settings webDAVBackupSettings, target url.URL, method string, body io.Reader, length int64, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("WebDAV %s request is invalid", method)
	}
	if settings.Username != "" {
		req.SetBasicAuth(settings.Username, settings.Password)
	}
	if body != nil {
		req.ContentLength = length
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := webDAVBackupHTTPClient.Do(req)
	if err != nil {
		// Do not include raw request URLs or server-supplied text in status or logs.
		if ctx.Err() != nil {
			return nil, fmt.Errorf("WebDAV %s: %w", method, ctx.Err())
		}
		return nil, fmt.Errorf("WebDAV %s connection failed", method)
	}
	return resp, nil
}

func webDAVBackupCommand(ctx context.Context, settings webDAVBackupSettings, target url.URL, method string, body io.Reader, length int64, headers map[string]string, allowed ...int) error {
	resp, err := webDAVBackupRequest(ctx, settings, target, method, body, length, headers)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	for _, code := range allowed {
		if resp.StatusCode == code {
			return nil
		}
	}
	return fmt.Errorf("WebDAV %s failed (HTTP %d)", method, resp.StatusCode)
}

func ensureWebDAVBackupFolder(ctx context.Context, settings webDAVBackupSettings) (url.URL, error) {
	endpoint, err := parseWebDAVBackupURL(settings)
	if err != nil {
		return url.URL{}, err
	}
	folder, err := normalizeWebDAVBackupFolder(settings.Folder)
	if err != nil {
		return url.URL{}, err
	}
	destination := webDAVBackupChild(endpoint, folder+"/")
	resp, err := requestWebDAVBackupProperties(ctx, settings, destination, "0")
	if err != nil {
		return url.URL{}, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusMultiStatus:
		return destination, nil
	case http.StatusNotFound:
		// Missing collections are created below, starting with the parent.
	default:
		return url.URL{}, fmt.Errorf("WebDAV PROPFIND failed (HTTP %d)", resp.StatusCode)
	}
	for _, part := range strings.Split(folder, "/") {
		endpoint = webDAVBackupChild(endpoint, part+"/")
		if err := webDAVBackupCommand(ctx, settings, endpoint, "MKCOL", nil, 0, nil, http.StatusCreated, http.StatusMethodNotAllowed); err != nil {
			return url.URL{}, err
		}
	}
	return endpoint, nil
}

type webDAVBackupProperties struct {
	Collection *struct{} `xml:"DAV: collection"`
}

func requestWebDAVBackupProperties(ctx context.Context, settings webDAVBackupSettings, target url.URL, depth string) (*http.Response, error) {
	return webDAVBackupRequest(ctx, settings, target, "PROPFIND", strings.NewReader(webDAVBackupPropertiesQuery), int64(len(webDAVBackupPropertiesQuery)), map[string]string{
		"Depth": depth, "Content-Type": "application/xml; charset=utf-8",
	})
}

func listWebDAVBackupArchives(ctx context.Context, settings webDAVBackupSettings, folder url.URL) ([]remoteBackupArchive, error) {
	resp, err := requestWebDAVBackupProperties(ctx, settings, folder, "1")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("WebDAV PROPFIND failed (HTTP %d)", resp.StatusCode)
	}
	var listing struct {
		XMLName xml.Name `xml:"DAV: multistatus"`
		Entries []struct {
			Href       string `xml:"DAV: href"`
			Properties []struct {
				Status string `xml:"DAV: status"`
				Props  struct {
					Type     *webDAVBackupProperties `xml:"DAV: resourcetype"`
					Modified string                  `xml:"DAV: getlastmodified"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&listing); err != nil {
		return nil, errors.New("WebDAV directory listing is invalid or too large")
	}
	archives := make([]remoteBackupArchive, 0, len(listing.Entries))
	seen := make(map[string]bool)
	containsCollection := false
	for _, entry := range listing.Entries {
		href, err := folder.Parse(strings.TrimSpace(entry.Href))
		if err != nil || href.Scheme != folder.Scheme || !strings.EqualFold(href.Host, folder.Host) || href.User != nil || href.RawQuery != "" || href.Fragment != "" {
			continue
		}
		if strings.TrimSuffix(href.Path, "/") == strings.TrimSuffix(folder.Path, "/") {
			for _, prop := range entry.Properties {
				status := strings.Fields(prop.Status)
				if len(status) >= 2 && status[1] == "200" && prop.Props.Type != nil && prop.Props.Type.Collection != nil {
					containsCollection = true
					break
				}
			}
			continue
		}
		if !strings.HasPrefix(href.Path, folder.Path) {
			continue
		}
		name := strings.TrimPrefix(href.Path, folder.Path)
		if strings.ContainsAny(name, "/\\") || !strings.HasPrefix(name, backupArchivePrefix) || !strings.HasSuffix(strings.ToLower(name), ".zip") || seen[name] {
			continue
		}
		for _, prop := range entry.Properties {
			status := strings.Fields(prop.Status)
			if len(status) < 2 || status[1] != "200" || prop.Props.Type == nil || prop.Props.Type.Collection != nil {
				continue
			}
			modified, err := http.ParseTime(strings.TrimSpace(prop.Props.Modified))
			if err == nil {
				archives = append(archives, remoteBackupArchive{ID: name, ModTime: modified})
				seen[name] = true
				break
			}
		}
	}
	if !containsCollection {
		return nil, errors.New("WebDAV did not return the requested backup directory")
	}
	return archives, nil
}

func testWebDAVBackup(ctx context.Context, settings webDAVBackupSettings) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	folder, err := ensureWebDAVBackupFolder(ctx, settings)
	if err != nil {
		return err
	}
	_, err = listWebDAVBackupArchives(ctx, settings, folder)
	return err
}

func uploadWebDAVBackupArchive(ctx context.Context, archivePath string, settings webDAVBackupSettings) error {
	setupCtx, cancelSetup := context.WithTimeout(ctx, 30*time.Second)
	folder, err := ensureWebDAVBackupFolder(setupCtx, settings)
	cancelSetup()
	if err != nil {
		return err
	}
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("WebDAV backup source: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("WebDAV backup source: %w", err)
	}
	name := filepath.Base(archivePath)
	temporary := webDAVBackupChild(folder, name+".part")
	destination := webDAVBackupChild(folder, name)
	defer func() {
		if err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = webDAVBackupCommand(cleanupCtx, settings, temporary, http.MethodDelete, nil, 0, nil, http.StatusNoContent, http.StatusNotFound)
		}
	}()
	uploadCtx, cancelUpload := context.WithTimeout(ctx, 10*time.Minute)
	err = webDAVBackupCommand(uploadCtx, settings, temporary, http.MethodPut, file, info.Size(), map[string]string{"Content-Type": "application/zip"}, http.StatusCreated, http.StatusOK, http.StatusNoContent)
	cancelUpload()
	if err != nil {
		return err
	}
	finalizeCtx, cancelFinalize := context.WithTimeout(ctx, 30*time.Second)
	defer cancelFinalize()
	err = webDAVBackupCommand(finalizeCtx, settings, temporary, "MOVE", nil, 0, map[string]string{
		"Destination": destination.String(), "Overwrite": "F",
	}, http.StatusCreated, http.StatusNoContent)
	if err != nil {
		return err
	}
	archives, err := listWebDAVBackupArchives(finalizeCtx, settings, folder)
	if err != nil {
		return err
	}
	for _, archive := range selectRemoteBackupArchivesToDelete(archives, time.Now()) {
		if err := webDAVBackupCommand(finalizeCtx, settings, webDAVBackupChild(folder, archive.ID), http.MethodDelete, nil, 0, nil, http.StatusNoContent, http.StatusOK, http.StatusNotFound); err != nil {
			return err
		}
	}
	return nil
}
