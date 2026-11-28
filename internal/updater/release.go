package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const Repository = "https://github.com/johnfan12/NodeBridge"

var versionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$`)

func ValidVersion(v string) bool { return versionPattern.MatchString(v) }

func Newer(a, b string) bool {
	if !ValidVersion(a) || !ValidVersion(b) {
		return false
	}
	x, y := strings.Split(a[1:], "."), strings.Split(b[1:], ".")
	for i := range x {
		xn, _ := strconv.Atoi(x[i])
		yn, _ := strconv.Atoi(y[i])
		if xn != yn {
			return xn > yn
		}
	}
	return false
}

func AllowedHost(host string) bool {
	switch host {
	case "github.com", "api.github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
		return true
	}
	return false
}

func AllowedAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	return err == nil && port == "443" && AllowedHost(host)
}

func HTTPClient(dial func(context.Context, string, string) (net.Conn, error)) *http.Client {
	t := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: dial, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second, MaxConnsPerHost: 2}
	if dial != nil {
		t.Proxy = nil
	} // The node relay supplies only an opaque connection; normal TLS verification still runs.
	return &http.Client{Transport: t, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 || r.URL.Scheme != "https" || !AllowedHost(r.URL.Hostname()) || (r.URL.Port() != "" && r.URL.Port() != "443") {
			return errors.New("更新下载重定向目标不在允许列表")
		}
		return nil
	}}
}

type Release struct {
	Version   string    `json:"version"`
	URL       string    `json:"url"`
	CheckedAt time.Time `json:"checked_at"`
}

func Latest(ctx context.Context, client *http.Client) (Release, error) {
	b, err := fetch(ctx, client, "https://api.github.com/repos/johnfan12/NodeBridge/releases/latest", 1024*1024)
	if err != nil {
		return Release{}, err
	}
	var v struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err = json.Unmarshal(b, &v); err != nil || !ValidVersion(v.Tag) || v.Draft || v.Prerelease {
		return Release{}, errors.New("未找到有效的正式发布版本")
	}
	names := map[string]bool{}
	for _, a := range v.Assets {
		names[a.Name] = true
	}
	if !names["SHA256SUMS"] || !names["nodebridge-linux-amd64.tar.gz"] || !names["nodebridge-linux-arm64.tar.gz"] {
		return Release{}, errors.New("发布文件尚未齐全，请稍后检查")
	}
	return Release{v.Tag, Repository + "/releases/tag/" + v.Tag, time.Now().UTC()}, nil
}

func fetch(ctx context.Context, client *http.Client, rawURL string, limit int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !AllowedHost(u.Hostname()) {
		return nil, errors.New("更新来源不允许")
	}
	var last error
	const maxAttempts = 10
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "NodeBridge-updater")
		r, err := client.Do(req)
		if err == nil {
			var b []byte
			if r.StatusCode == 200 {
				b, err = io.ReadAll(io.LimitReader(r.Body, limit+1))
				if err == nil && int64(len(b)) > limit {
					err = errors.New("更新文件超过大小限制")
				}
			} else {
				err = fmt.Errorf("更新服务器返回 HTTP %d", r.StatusCode)
			}
			r.Body.Close()
			if err == nil {
				return b, nil
			}
			if r.StatusCode >= 400 && r.StatusCode < 500 && r.StatusCode != 429 {
				return nil, err
			}
		}
		last = err
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second * time.Duration(min(attempt, 3))):
			}
		}
	}
	return nil, fmt.Errorf("下载失败，已尝试 %d 次: %w", maxAttempts, last)
}

// The worker always obtains the manifest over verified HTTPS from the fixed repository.
func Download(ctx context.Context, client *http.Client, version, arch, destination string, stage func(string)) error {
	return download(ctx, client, version, arch, destination, stage, "")
}

func download(ctx context.Context, client *http.Client, version, arch, destination string, stage func(string), cacheListen string) error {
	if !ValidVersion(version) || (arch != "amd64" && arch != "arm64") {
		return errors.New("版本或架构不支持")
	}
	stage("checking")
	expected, err := archiveDigest(ctx, client, version, arch)
	if err != nil {
		return err
	}
	stage("downloading")
	var data []byte
	if cacheListen != "" {
		data, err = readLocalArchive(ctx, cacheListen, version, arch)
		if err != nil {
			data = nil
		}
	}
	if data == nil {
		data, err = fetchArchive(ctx, client, version, arch)
	}
	if err != nil {
		return err
	}
	stage("verifying")
	h := sha256.Sum256(data)
	if hex.EncodeToString(h[:]) != expected {
		return errors.New("安装包 SHA-256 不匹配，已停止更新")
	}
	return extractBinary(bytes.NewReader(data), destination)
}

func archiveDigest(ctx context.Context, client *http.Client, version, arch string) (string, error) {
	base := Repository + "/releases/download/" + version + "/"
	sums, err := fetch(ctx, client, base+"SHA256SUMS", 64*1024)
	if err != nil {
		return "", err
	}
	asset := "nodebridge-linux-" + arch + ".tar.gz"
	expected := ""
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset {
			if expected != "" {
				return "", errors.New("重复的发布校验记录")
			}
			expected = fields[0]
		}
	}
	digest, err := hex.DecodeString(expected)
	if err != nil || len(digest) != sha256.Size {
		return "", errors.New("发布校验和缺失或无效")
	}
	return expected, nil
}

// FetchVerifiedArchive validates a new cache entry before it is shared.
func FetchVerifiedArchive(ctx context.Context, client *http.Client, version, arch string) ([]byte, error) {
	data, err := fetchArchive(ctx, client, version, arch)
	if err != nil {
		return nil, err
	}
	expected, err := archiveDigest(ctx, client, version, arch)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expected {
		return nil, errors.New("缓存包校验失败")
	}
	return data, nil
}

func fetchArchive(ctx context.Context, client *http.Client, version, arch string) ([]byte, error) {
	if !ValidVersion(version) || (arch != "amd64" && arch != "arm64") {
		return nil, errors.New("版本或架构不支持")
	}
	return fetch(ctx, client, Repository+"/releases/download/"+version+"/nodebridge-linux-"+arch+".tar.gz", 128<<20)
}

func readLocalArchive(ctx context.Context, listen, version, arch string) ([]byte, error) {
	host, _, err := net.SplitHostPort(listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("缓存仅允许回环地址")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+listen+"/api/update/archive/"+version+"/"+arch, nil)
	if err != nil {
		return nil, err
	}
	c := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 4 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("缓存不可用")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (128<<20)+1))
	if len(data) > 128<<20 {
		return nil, errors.New("安装包过大")
	}
	return data, err
}

func extractBinary(reader io.Reader, destination string) error {
	gz, err := gzip.NewReader(reader)
	if err != nil {
		return err
	}
	defer gz.Close()
	t := tar.NewReader(io.LimitReader(gz, 256*1024*1024))
	found := false
	for {
		header, err := t.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Name != "nodebridge" {
			continue
		}
		if found || header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > 128*1024*1024 {
			return errors.New("发布二进制格式无效")
		}
		found = true
		f, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(f, t)
		syncErr := f.Sync()
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if !found {
		return errors.New("安装包缺少 nodebridge")
	}
	return nil
}
