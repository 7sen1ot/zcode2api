package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"zcode2api/internal/shared"
)

const UpdateRepository = "7sen1ot/zcode2api"

var updateVersionPattern = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+][0-9A-Za-z.-]+)?$`)

type releaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type githubRelease struct {
	Tag         string         `json:"tag_name"`
	URL         string         `json:"html_url"`
	Body        string         `json:"body"`
	PublishedAt string         `json:"published_at"`
	Draft       bool           `json:"draft"`
	Prerelease  bool           `json:"prerelease"`
	Assets      []releaseAsset `json:"assets"`
}

type UpdateReleaseCache struct {
	Release   githubRelease `json:"release"`
	CheckedAt int64         `json:"checked_at"`
	ETag      string        `json:"etag"`
	Mirror    string        `json:"mirror,omitempty"`
}

// Compare release numbers so a local hotfix never gets replaced by the same
// published base version. Only a newer stable release is offered.
func updateVersionNumbers(version string) ([3]uint64, bool) {
	var numbers [3]uint64
	parts := updateVersionPattern.FindStringSubmatch(version)
	if len(parts) != 4 {
		return numbers, false
	}
	for index := range numbers {
		n, err := strconv.ParseUint(parts[index+1], 10, 64)
		if err != nil {
			return numbers, false
		}
		numbers[index] = n
	}
	return numbers, true
}

func NewerUpdate(current, latest string) bool {
	old, oldOK := updateVersionNumbers(current)
	next, nextOK := updateVersionNumbers(latest)
	if !oldOK || !nextOK {
		return false
	}
	for index := range old {
		if next[index] != old[index] {
			return next[index] > old[index]
		}
	}
	return false
}

func UpdateAssets(release githubRelease) (releaseAsset, releaseAsset, error) {
	extension := ".tar.gz"
	if runtime.GOOS == "windows" {
		extension = ".zip"
	}
	name := fmt.Sprintf("zcode2api_%s_%s_%s%s", release.Tag, runtime.GOOS, runtime.GOARCH, extension)
	var binary, checksums releaseAsset
	for _, asset := range release.Assets {
		switch asset.Name {
		case name:
			if binary.Name != "" {
				return binary, checksums, fmt.Errorf("发行包名称重复")
			}
			binary = asset
		case "SHA256SUMS":
			if checksums.Name != "" {
				return binary, checksums, fmt.Errorf("校验文件名称重复")
			}
			checksums = asset
		}
	}
	if binary.Name == "" || checksums.Name == "" || binary.Size <= 0 || binary.Size > UpdateArchiveLimit || checksums.Size > 1<<20 {
		return binary, checksums, fmt.Errorf("该版本缺少当前平台发行包或 SHA256SUMS")
	}
	for _, asset := range []releaseAsset{binary, checksums} {
		expected := "https://github.com/" + UpdateRepository + "/releases/download/" + release.Tag + "/" + asset.Name
		if asset.URL != expected {
			return binary, checksums, fmt.Errorf("发行包下载地址与官方仓库不一致")
		}
	}
	return binary, checksums, nil
}

func FetchUpdateRelease(ctx context.Context, client *http.Client, cache UpdateReleaseCache, mirror string) (UpdateReleaseCache, error) {
	etag := ""
	if cache.Mirror == mirror {
		etag = cache.ETag
	}
	response, err := UpdateGET(ctx, client, "https://api.github.com/repos/"+UpdateRepository+"/releases/latest", etag, mirror)
	if err != nil {
		return cache, err
	}
	defer response.Body.Close()
	if response.StatusCode == 304 {
		if cache.Release.Tag == "" {
			return cache, fmt.Errorf("GitHub 版本缓存无效，请重新检查")
		}
		cache.CheckedAt = shared.NowMS()
		return cache, nil
	}
	var release githubRelease
	if err = json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&release); err != nil {
		return cache, fmt.Errorf("GitHub 版本信息格式无效")
	}
	if _, valid := updateVersionNumbers(release.Tag); !valid || strings.ContainsAny(release.Tag, "-+") || release.Draft || release.Prerelease ||
		release.URL != "https://github.com/"+UpdateRepository+"/releases/tag/"+release.Tag {
		return cache, fmt.Errorf("GitHub 未返回有效的正式版本")
	}
	return UpdateReleaseCache{Release: release, CheckedAt: shared.NowMS(), ETag: response.Header.Get("ETag"), Mirror: mirror}, nil
}
