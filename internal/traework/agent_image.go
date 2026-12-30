package traework

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"wild-work/internal/auth"
)

const imageInit = "/api/ide/v1/get_resource_upload_url"
const imageCommit = "/api/ide/v1/commit_resource_upload_result"
const maxAgentImage = 5 << 20

type agentImage struct {
	data      []byte
	mime, ext string
}
type uploadFailure struct {
	step   string
	status int
}

func (e *uploadFailure) Error() string {
	return fmt.Sprintf("TraeCode image %s failed (status %d)", e.step, e.status)
}

func decodeAgentImage(part agentMap) (agentImage, error) {
	var im agentImage
	raw, _ := part["image_url"].(string)
	if obj, ok := part["image_url"].(agentMap); ok {
		raw, _ = obj["url"].(string)
	}
	if src, ok := part["source"].(agentMap); ok && src["type"] == "base64" {
		mime, _ := src["media_type"].(string)
		data, _ := src["data"].(string)
		raw = "data:" + mime + ";base64," + data
	}
	prefix, b64, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasPrefix(prefix, "data:image/") || !strings.HasSuffix(prefix, ";base64") {
		return im, fmt.Errorf("TraeCode requires an inline base64 image (PNG, JPEG, GIF or WebP)")
	}
	if len(b64) > base64.StdEncoding.EncodedLen(maxAgentImage) {
		return im, fmt.Errorf("TraeCode image exceeds 5 MiB")
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(data) == 0 || len(data) > maxAgentImage {
		return im, fmt.Errorf("invalid TraeCode image data")
	}
	mime := http.DetectContentType(data)
	ext := map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/gif": "gif", "image/webp": "webp"}[mime]
	if ext == "" || strings.Replace(prefix, "image/jpg;", "image/jpeg;", 1) != "data:"+mime+";base64" {
		return im, fmt.Errorf("invalid TraeCode image format")
	}
	return agentImage{data, mime, ext}, nil
}

func agentHeaders(req *http.Request) {
	for _, prefix := range []string{"X-App-Version", "X-Ide-Version"} {
		req.Header.Set(prefix, "3.4.42")
		req.Header.Set(prefix+"-Code", "20261217")
	}
	req.Header.Set("X-Request-Id", agentID())
	req.Header.Set("X-User-Region", "CN")
}

func (c *Client) imagePost(a *auth.Auth, path string, body agentMap) (agentMap, error) {
	req, err := http.NewRequest("POST", c.agentBase()+path, strings.NewReader(agentJSON(body)))
	if err != nil {
		return nil, &uploadFailure{path, 0}
	}
	SOLOHeaders(req, a, false)
	agentHeaders(req)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, &uploadFailure{path, 0}
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, &uploadFailure{path, res.StatusCode}
	}
	var obj agentMap
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&obj)
	if err == io.EOF && path == imageCommit {
		return nil, nil
	}
	if err != nil {
		return nil, &uploadFailure{path, res.StatusCode}
	}
	for _, k := range []string{"Result", "result", "data", "Data"} {
		if inner, ok := obj[k].(agentMap); ok {
			return inner, nil
		}
	}
	return obj, nil
}
func imageField(obj agentMap, keys ...string) string {
	for _, k := range keys {
		if s, _ := obj[k].(string); s != "" {
			return s
		}
	}
	return ""
}
func imageOverride(obj any) string {
	switch v := obj.(type) {
	case agentMap:
		if id := imageField(v, "override_resource_id", "overrideResourceId"); id != "" {
			return id
		}
		for _, x := range v {
			if id := imageOverride(x); id != "" {
				return id
			}
		}
	case []any:
		for _, x := range v {
			if id := imageOverride(x); id != "" {
				return id
			}
		}
	}
	return ""
}

func (c *Client) uploadAgentImage(a *auth.Auth, im agentImage) (string, error) {
	meta, err := c.imagePost(a, imageInit, agentMap{"targets": []string{agentID() + "." + im.ext}, "biz_type": "image"})
	if err != nil {
		return "", err
	}
	stores, _ := meta["store_infos"].([]any)
	if len(stores) == 0 {
		stores, _ = meta["storeInfos"].([]any)
	}
	if len(stores) == 0 {
		return "", &uploadFailure{"metadata", 0}
	}
	store, _ := stores[0].(agentMap)
	uri := imageField(store, "store_uri", "storeUri")
	dest := uri
	if !strings.Contains(uri, "://") {
		host := imageField(meta, "upload_hosts", "uploadHosts")
		for _, key := range []string{"upload_hosts", "uploadHosts"} {
			if hosts, ok := meta[key].([]any); ok && len(hosts) > 0 {
				host, _ = hosts[0].(string)
			}
		}
		if host == "" {
			return "", &uploadFailure{"host", 0}
		}
		if !strings.Contains(host, "://") {
			host = "https://" + host
		}
		dest = strings.TrimRight(host, "/") + "/" + strings.TrimLeft(uri, "/")
	}
	req, err := http.NewRequest("PUT", dest, bytes.NewReader(im.data))
	if uri == "" || err != nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil {
		return "", &uploadFailure{"destination", 0}
	}
	// The storage host only receives the scoped upload authorization.
	req.Header.Set("Authorization", imageField(store, "auth", "Authorization"))
	req.Header.Set("Content-Type", im.mime)
	req.Header.Set("Content-CRC32", fmt.Sprintf("%08x", crc32.ChecksumIEEE(im.data)))
	hc := *c.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Do(req)
	if err != nil {
		return "", &uploadFailure{"PUT", 0}
	}
	res.Body.Close()
	if res.StatusCode/100 != 2 {
		return "", &uploadFailure{"PUT", res.StatusCode}
	}
	ids := []string{uri}
	commit, err := c.imagePost(a, imageCommit, agentMap{"oids": ids, "success_oids": ids, "session_key": imageField(meta, "session_key", "sessionKey"), "biz_type": "image"})
	if err != nil {
		return "", err
	}
	if id := imageOverride(commit); id != "" {
		return id, nil
	}
	if id := imageOverride(meta); id != "" {
		return id, nil
	}
	return uri, nil
}
