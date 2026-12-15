package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/radryc/monofs/internal/transport"
)

func printPrettyJSON(body []byte) error {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, bytes.TrimSpace(body), "", "  "); err != nil {
		return fmt.Errorf("invalid JSON response: %w", err)
	}
	fmt.Println(pretty.String())
	return nil
}

func routerRequest(
	tr transport.Config,
	method, url string,
	body io.Reader,
	contentType string,
	timeout time.Duration,
) (int, []byte, error) {
	client := transportHTTPClient(tr, &http.Client{Timeout: timeout})
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// uploadLocalRepositoryUploads uploads a local directory's working tree through
// the router's multipart upload API (the same path the UI uses).
func uploadLocalRepository(tr transport.Config, routerHTTP, source, sourceID, ref string) error {
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("source directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("--source must be a directory for upload")
	}
	if strings.TrimSpace(sourceID) == "" {
		abs, err := filepath.Abs(source)
		if err != nil {
			return err
		}
		sourceID = filepath.Base(abs)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("source_id", strings.TrimSpace(sourceID)); err != nil {
		return err
	}
	if strings.TrimSpace(ref) != "" {
		if err := mw.WriteField("ref", strings.TrimSpace(ref)); err != nil {
			return err
		}
	}
	fileCount := 0
	err = filepath.WalkDir(source, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" && path != source {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || strings.HasPrefix(rel, "../") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := mw.WriteField("paths", rel); err != nil {
			return err
		}
		part, err := mw.CreateFormFile("files", rel)
		if err != nil {
			return err
		}
		if _, err := part.Write(data); err != nil {
			return err
		}
		fileCount++
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk source directory: %w", err)
	}
	if fileCount == 0 {
		return fmt.Errorf("no uploadable files in %s", source)
	}
	if err := mw.Close(); err != nil {
		return err
	}

	endpoint := tr.HTTPURL(routerHTTP) + "/api/ingest/file"
	client := transportHTTPClient(tr, &http.Client{Timeout: 120 * time.Second})
	req, err := http.NewRequest(http.MethodPost, endpoint, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Client-ID", "monofs-admin")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read upload response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("API error: %s - %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func listFilesystem(tr transport.Config, routerHTTP, path string) error {
	if strings.TrimSpace(path) == "" {
		path = "/"
	}
	endpoint := tr.HTTPURL(routerHTTP) + "/api/fs/ls?path=" + url.QueryEscape(path)
	status, body, err := routerRequest(tr, http.MethodGet, endpoint, nil, "", 15*time.Second)
	if err != nil {
		return fmt.Errorf("list filesystem: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("API error: HTTP %d - %s", status, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func searchRouter(tr transport.Config, routerHTTP, query, storageID string, maxResults int, stats bool) error {
	if stats {
		endpoint := tr.HTTPURL(routerHTTP) + "/api/search/stats"
		status, body, err := routerRequest(tr, http.MethodGet, endpoint, nil, "", 15*time.Second)
		if err != nil {
			return fmt.Errorf("search stats: %w", err)
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("API error: HTTP %d - %s", status, strings.TrimSpace(string(body)))
		}
		return printPrettyJSON(body)
	}
	if strings.TrimSpace(query) == "" {
		return fmt.Errorf("--query is required unless --stats is set")
	}
	if maxResults <= 0 {
		maxResults = 20
	}
	payload := map[string]any{
		"query":       query,
		"max_results": maxResults,
	}
	if strings.TrimSpace(storageID) != "" {
		payload["storage_id"] = strings.TrimSpace(storageID)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := tr.HTTPURL(routerHTTP) + "/api/search"
	status, body, err := routerRequest(tr, http.MethodPost, endpoint, bytes.NewReader(encoded), "application/json", 30*time.Second)
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("API error: HTTP %d - %s", status, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}

func readFileContent(tr transport.Config, routerHTTP, storageID, filePath, format string) error {
	if strings.TrimSpace(storageID) == "" || strings.TrimSpace(filePath) == "" {
		return fmt.Errorf("--storage-id and --path are required")
	}
	payload, err := json.Marshal(map[string]string{
		"storage_id": storageID,
		"file_path":  filePath,
	})
	if err != nil {
		return err
	}
	endpoint := tr.HTTPURL(routerHTTP) + "/api/file/content"
	status, body, err := routerRequest(tr, http.MethodPost, endpoint, bytes.NewReader(payload), "application/json", 60*time.Second)
	if err != nil {
		return fmt.Errorf("read file content: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("API error: HTTP %d - %s", status, strings.TrimSpace(string(body)))
	}
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		return printPrettyJSON(body)
	}
	var response struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decode file content: %w", err)
	}
	fmt.Print(response.Content)
	if response.Content != "" && !strings.HasSuffix(response.Content, "\n") {
		fmt.Println()
	}
	return nil
}

func showGuardianView(tr transport.Config, routerHTTP, action string) error {
	var endpoint string
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "", "partitions":
		endpoint = tr.HTTPURL(routerHTTP) + "/api/guardian/partitions"
	case "clients":
		endpoint = tr.HTTPURL(routerHTTP) + "/api/guardian/clients"
	default:
		return fmt.Errorf("unknown guardian action %q (use partitions or clients)", action)
	}
	status, body, err := routerRequest(tr, http.MethodGet, endpoint, nil, "", 15*time.Second)
	if err != nil {
		return fmt.Errorf("guardian view: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("API error: HTTP %d - %s", status, strings.TrimSpace(string(body)))
	}
	return printPrettyJSON(body)
}
