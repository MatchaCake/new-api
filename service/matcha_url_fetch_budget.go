package service

// Fork-only (抹茶公益站): limits on the URLs the site downloads for one request.
//
// The site downloads URLs a user puts in a request (to count tokens on
// streamed requests, and to convert OpenAI-format requests for Claude). It had
// no limit on how many, no overall time limit, did not stop when the client
// went away, and its error told the user which private address a host name
// resolved to. Per request now (matcha_url_fetch.*, 0 = unlimited):
//
//   - at most max_urls_per_request distinct URLs (20); more is a 400 before
//     anything is downloaded (MatchaCheckRequestURLCount) and, as a backstop,
//     when the next download would exceed it;
//   - all downloads together within total_timeout_seconds (60) of the first;
//   - at most total_mb_per_request MB downloaded in total (64); each file
//     keeps the MAX_FILE_DOWNLOAD_MB limit;
//   - every download runs on the request's context, so it stops when the
//     client goes away;
//   - a failed download tells the user only that the URL could not be
//     downloaded; the reason (which can name resolved addresses) goes to the
//     server log.
//
// The SSRF protection is unchanged: the same pre-flight check
// (ValidateSSRFProtectedFetchURL) and the same protected client (redirect
// re-checks, dialing only validated addresses) as DoDownloadRequest, whose
// non-worker branch matchaDoDownloadRequest mirrors with a context. Worker
// mode still goes through DoDownloadRequest without a context.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
)

// ErrorCodeURLDownloadLimit is the stable error code of the 400s below.
const ErrorCodeURLDownloadLimit = "url_download_limit_exceeded"

const contextKeyURLFetchBudget = "matcha_url_fetch_budget"

type urlFetchBudget struct {
	mu       sync.Mutex
	count    int
	bytes    int64
	deadline time.Time
}

func urlDownloadLimitError(message string) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New(message), ErrorCodeURLDownloadLimit, http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

func tooManyURLsError(limit int) *types.NewAPIError {
	return urlDownloadLimitError(fmt.Sprintf("请求里需要站点下载的网址太多，每个请求最多 %d 个，请改用 base64 或减少网址。"+
		" Too many URLs for the site to download in one request (at most %d); send the files as base64 or use fewer URLs.", limit, limit))
}

// MatchaCheckRequestURLCount answers a 400 when the request lists more
// distinct URL files than one request may download.
func MatchaCheckRequestURLCount(files []*types.FileMeta) *types.NewAPIError {
	limit := operation_setting.GetMatchaURLFetchSetting().MaxURLsPerRequest
	if limit <= 0 {
		return nil
	}
	urls := map[string]bool{}
	for _, file := range files {
		if file == nil {
			continue
		}
		if source, ok := file.Source.(*types.URLSource); ok {
			urls[source.URL] = true
		}
	}
	if len(urls) > limit {
		return tooManyURLsError(limit)
	}
	return nil
}

// matchaDownloadForRequest downloads url for the request in c within the
// request's budget. The returned body counts against the byte budget and
// releases the download's context when closed.
func matchaDownloadForRequest(c *gin.Context, url string, reason ...string) (*http.Response, error) {
	if c == nil || c.Request == nil {
		return DoDownloadRequest(url, reason...)
	}
	setting := operation_setting.GetMatchaURLFetchSetting()
	budget := requestURLFetchBudget(c, setting)

	budget.mu.Lock()
	if setting.MaxURLsPerRequest > 0 && budget.count >= setting.MaxURLsPerRequest {
		budget.mu.Unlock()
		return nil, tooManyURLsError(setting.MaxURLsPerRequest)
	}
	budget.count++
	deadline := budget.deadline
	budget.mu.Unlock()

	if !deadline.IsZero() && time.Now().After(deadline) {
		return nil, totalTimeoutError(setting.TotalTimeoutSeconds)
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	if !deadline.IsZero() {
		cancel()
		ctx, cancel = context.WithDeadline(c.Request.Context(), deadline)
	}
	resp, err := matchaDoDownloadRequest(ctx, url, reason...)
	if err != nil {
		cancel()
		if !deadline.IsZero() && errors.Is(err, context.DeadlineExceeded) {
			return nil, totalTimeoutError(setting.TotalTimeoutSeconds)
		}
		logger.LogWarn(c, common.LogText("downloading %s for the request failed: %s", common.MaskSensitiveInfo(url), err.Error()))
		return nil, errors.New("网址无法下载（地址不允许或无法访问）/ the URL could not be downloaded (address not allowed or not reachable)")
	}
	resp.Body = &budgetedBody{body: resp.Body, cancel: cancel, budget: budget, setting: setting, deadline: deadline}
	return resp, nil
}

func requestURLFetchBudget(c *gin.Context, setting operation_setting.MatchaURLFetchSetting) *urlFetchBudget {
	if value, ok := c.Get(contextKeyURLFetchBudget); ok {
		if budget, ok := value.(*urlFetchBudget); ok {
			return budget
		}
	}
	budget := &urlFetchBudget{}
	if setting.TotalTimeoutSeconds > 0 {
		budget.deadline = time.Now().Add(time.Duration(setting.TotalTimeoutSeconds) * time.Second)
	}
	c.Set(contextKeyURLFetchBudget, budget)
	return budget
}

func totalTimeoutError(seconds int) *types.NewAPIError {
	return urlDownloadLimitError(fmt.Sprintf("站点下载请求里的网址总共超过 %d 秒，已停止，请改用 base64 或换更快的地址。"+
		" Downloading the request's URLs took longer than %d seconds in total and was stopped; send the files as base64 or use faster hosts.", seconds, seconds))
}

func totalSizeError(mb int) *types.NewAPIError {
	return urlDownloadLimitError(fmt.Sprintf("请求里的网址文件加起来超过 %d MB，请改用 base64 或减少文件。"+
		" The files behind the request's URLs exceed %d MB in total; send them as base64 or use fewer files.", mb, mb))
}

// matchaDoDownloadRequest is DoDownloadRequest with a context.
func matchaDoDownloadRequest(ctx context.Context, originUrl string, reason ...string) (*http.Response, error) {
	if system_setting.EnableWorker() {
		return DoDownloadRequest(originUrl, reason...)
	}
	if err := ValidateSSRFProtectedFetchURL(originUrl); err != nil {
		return nil, fmt.Errorf("request reject: %v", err)
	}
	common.SysLog(common.LogText("downloading from origin: %s, reason: %s", common.MaskSensitiveInfo(originUrl), strings.Join(reason, ", ")))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, originUrl, nil)
	if err != nil {
		return nil, err
	}
	return GetSSRFProtectedHTTPClient().Do(request)
}

type budgetedBody struct {
	body     io.ReadCloser
	cancel   context.CancelFunc
	budget   *urlFetchBudget
	setting  operation_setting.MatchaURLFetchSetting
	deadline time.Time
}

func (b *budgetedBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 && b.setting.TotalMBPerRequest > 0 {
		b.budget.mu.Lock()
		b.budget.bytes += int64(n)
		over := b.budget.bytes > int64(b.setting.TotalMBPerRequest)*1024*1024
		b.budget.mu.Unlock()
		if over {
			return n, totalSizeError(b.setting.TotalMBPerRequest)
		}
	}
	if err != nil && !b.deadline.IsZero() && errors.Is(err, context.DeadlineExceeded) {
		return n, totalTimeoutError(b.setting.TotalTimeoutSeconds)
	}
	return n, err
}

func (b *budgetedBody) Close() error {
	err := b.body.Close()
	b.cancel()
	return err
}
