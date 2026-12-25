package version

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"time"
)

// latestPage leads to the page of the latest release, .../releases/tag/v1.2.3.
var latestPage = "https://github.com/aslafy-z/hauth/releases/latest"

var release = regexp.MustCompile(`^v?(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)

// IsRelease tells a published version from a build of someone's own.
func IsRelease(v string) bool { return release.MatchString(v) }

// Newer reports whether release a came after release b.
func Newer(a, b string) bool {
	x, y := release.FindStringSubmatch(a), release.FindStringSubmatch(b)
	if x == nil || y == nil {
		return false
	}
	for i := 1; i < len(x); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m > n
		}
	}
	return false
}

// Latest asks GitHub which release of hauth is the latest one.
func Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, latestPage, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "hauth")
	client := http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	to, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("%s: %s", latestPage, resp.Status)
	}
	m := release.FindStringSubmatch(path.Base(to.Path))
	if m == nil {
		return "", fmt.Errorf("%s leads to %s", latestPage, to.Redacted())
	}
	return m[1] + "." + m[2] + "." + m[3], nil
}
