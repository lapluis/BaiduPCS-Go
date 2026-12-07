package pcsdownload

import (
	"context"
	"errors"
	"fmt"
	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs"
	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs/pcserror"
	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsconfig"
	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsfunctions"
	"github.com/qjfoidnh/BaiduPCS-Go/pcstable"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/converter"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/filelock"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/taskframework"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsverbose"
	"github.com/qjfoidnh/BaiduPCS-Go/requester"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/downloader"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/transfer"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type (
	// DownloadMode 下载模式
	DownloadMode int

	// DownloadTaskUnit 下载的任务单元
	DownloadTaskUnit struct {
		taskInfo *taskframework.TaskInfo // 任务信息

		Cfg                *downloader.Config
		Config             *pcsconfig.PCSConfig
		PCS                *baidupcs.BaiduPCS
		ParentTaskExecutor *taskframework.TaskExecutor

		DownloadStatistic *DownloadStatistic // 下载统计

		// 可选项
		VerbosePrinter       *pcsverbose.PCSVerbose
		PrintFormat          string
		IsPrintStatus        bool // 是否输出各个下载线程的详细信息
		IsExecutedPermission bool // 下载成功后是否加上执行权限
		IsOverwrite          bool // 是否覆盖已存在的文件
		NoCheck              bool // 不校验文件
		DlinkPrefer          int  // 使用所有备选下载链接中的第几个链接
		ModifyMTime          bool // 下载的文件mtime修改为与网盘一致

		DownloadMode DownloadMode // 下载模式

		PcsPath  string // 要下载的网盘文件路径
		SavePath string // 保存的路径

		FileInfo                       *baidupcs.FileDirectory // 文件或目录详情
		Context                        context.Context
		Progress                       func(done, total, rate int64)
		OnProbe                        func(etag, modified string)
		OnTransferError                func(error)
		ExpectedETag, ExpectedModified string
		ProbeOnly                      bool // Inspect the current entity without writing a local file.
		lastFailedResult               *taskframework.TaskUnitRunResult
	}
)

const (
	// DefaultPrintFormat 默认的下载进度输出格式
	DefaultPrintFormat = "\r[%s] ↓ %s/%s %s/s in %s, left %s ............"
	//DownloadSuffix 文件下载后缀
	DownloadSuffix = ".BaiduPCS-Go-downloading"
	//StrDownloadInitError 初始化下载发生错误
	StrDownloadInitError = "初始化下载发生错误"
	// StrDownloadFailed 下载文件失败
	StrDownloadFailed = "下载文件失败"
	// StrDownloadGetDlinkFailed 获取下载链接失败
	StrDownloadGetDlinkFailed = "获取下载链接失败"
	// StrDownloadChecksumFailed 检测文件有效性失败
	StrDownloadChecksumFailed = "检测文件有效性失败"
	// StrDownloadCheckLengthFailed 检测文件大小一致性失败
	StrDownloadCheckLengthFailed = "检测文件大小一致性失败"
	// DefaultDownloadMaxRetry 默认下载失败最大重试次数
	DefaultDownloadMaxRetry = 3
)

const (
	DownloadModeLocate DownloadMode = iota
	DownloadModePCS
	DownloadModeStreaming
)

var (
	panClient     *requester.HTTPClient
	panClientOnce sync.Once
)

func (dtu *DownloadTaskUnit) SetTaskInfo(info *taskframework.TaskInfo) {
	dtu.taskInfo = info
}

func (dtu *DownloadTaskUnit) verboseInfof(format string, a ...interface{}) {
	if dtu.VerbosePrinter != nil {
		dtu.VerbosePrinter.Infof(format, a...)
	}
}

// download 执行下载
func (dtu *DownloadTaskUnit) download(downloadURL string, client *requester.HTTPClient) (err error) {
	ctx := dtu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		writer                 downloader.Writer
		file                   *os.File
		created                bool
		outputPath, checkpoint string
	)
	// All modes share the same panic boundary. Retain the transfer failure
	// as well as typed panic causes so callers can still classify the result.
	defer func() {
		if r := recover(); r != nil {
			cause, ok := r.(error)
			if !ok {
				cause = fmt.Errorf("%v", r)
			}
			err = errors.Join(err, fmt.Errorf("%s: panic: %w", StrDownloadFailed, cause))
		}
		if canceled := ctx.Err(); canceled != nil && !errors.Is(err, canceled) {
			err = errors.Join(err, canceled)
		}
		if file != nil {
			if err != nil && created {
				if cleanupErr := removeOwnedEmptyDownload(file, outputPath, checkpoint); cleanupErr != nil {
					dtu.verboseInfof("retain failed download output %s: %s\n", outputPath, cleanupErr)
				}
			}
			file.Close()
		}
	}()
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if dtu.ProbeOnly {
		size, resp, probeErr := BaiduPCSURLCheckFuncWithContext(ctx, client, downloadURL)
		if resp != nil {
			defer resp.Body.Close()
		}
		if probeErr != nil {
			return probeErr
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("download probe status %d", resp.StatusCode)
		}
		if size != dtu.FileInfo.Size {
			return downloader.ErrRemoteChanged
		}
		if dtu.OnProbe != nil {
			dtu.OnProbe(resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"))
		}
		return nil
	}
	if !dtu.Cfg.IsTest {
		// Keep the original handle and paths through recovery. Callback changes
		// to task settings must not redirect cleanup to another user's file.
		outputPath, err = filepath.Abs(dtu.SavePath)
		if err != nil {
			return err
		}

		// 创建下载的目录
		// 获取SavePath所在的目录
		dir := filepath.Dir(outputPath)
		fileInfo, err := os.Stat(dir)
		if err != nil {
			// 目录不存在, 创建
			err = os.MkdirAll(dir, 0777)
			if err != nil {
				return err
			}
		} else if !fileInfo.IsDir() {
			// SavePath所在的目录不是目录
			return fmt.Errorf("%s, %w", StrDownloadInitError, &os.PathError{Op: "mkdir", Path: dir, Err: errors.New("not a directory")})
		}

		checkpoint, err = filelock.CanonicalPath(outputPath + DownloadSuffix)
		if err != nil {
			return err
		}
		dtu.Cfg.InstanceStatePath = checkpoint
		file, created, err = openDownloadOutput(outputPath)
		if err != nil {
			return fmt.Errorf("%s, %w", StrDownloadInitError, err)
		}
		outputPath = file.Name()
		writer = file
	}

	der := downloader.NewDownloader(downloadURL, writer, dtu.Cfg)
	der.SetClient(client)
	der.SetDURLCheckFuncWithContext(func(ctx context.Context, client *requester.HTTPClient, url string) (size int64, resp *http.Response, err error) {
		size, resp, err = BaiduPCSURLCheckFuncWithContext(ctx, client, url)
		// A panicking probe callback never returns the response to Execute,
		// so that caller cannot install its normal response-close defer.
		defer func() {
			if r := recover(); r != nil {
				if resp != nil && resp.Body != nil {
					resp.Body.Close()
				}
				panic(r)
			}
		}()
		// Error documents have their own validators (or none). They cannot
		// establish that the file changed or replace the saved file identity.
		if err == nil && resp != nil && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
			etag, modified := resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")
			if (dtu.ExpectedETag != "" && dtu.ExpectedETag != etag) || (dtu.ExpectedETag == "" && dtu.ExpectedModified != "" && dtu.ExpectedModified != modified) {
				return size, resp, downloader.ErrRemoteChanged
			}
			if dtu.OnProbe != nil {
				dtu.OnProbe(etag, modified)
			}
		}
		return size, resp, err
	})
	//der.SetFileContentLength(dtu.FileInfo.Size)
	der.SetStatusCodeBodyCheckFunc(func(respBody io.Reader) error {
		// 返回的错误可能是pcs的json
		// 解析错误
		return pcserror.DecodePCSJSONError(baidupcs.OperationDownloadFile, respBody)
	})

	// 检查输出格式
	if dtu.PrintFormat == "" {
		dtu.PrintFormat = DefaultPrintFormat
	}

	der.OnDownloadStatusEvent(func(status transfer.DownloadStatuser, workersCallback func(downloader.RangeWorkerFunc)) {
		if dtu.Progress != nil {
			dtu.Progress(status.Downloaded(), status.TotalSize(), status.SpeedsPerSecond())
		}
		// 状态回调会在 Execute 返回前完成，最终结果在其后输出。
		builder := &strings.Builder{}
		if dtu.IsPrintStatus {
			// 输出所有的worker状态
			var (
				tb = pcstable.NewTable(builder)
			)
			tb.SetHeader([]string{"#", "status", "range", "left", "speeds", "error"})
			workersCallback(func(key int, worker *downloader.Worker) bool {
				wrange := worker.GetRange()
				tb.Append([]string{fmt.Sprint(worker.ID()), worker.GetStatus().StatusText(), wrange.ShowDetails(), strconv.FormatInt(wrange.Len(), 10), strconv.FormatInt(worker.GetSpeedsPerSecond(), 10), fmt.Sprint(worker.Err())})
				return true
			})

			// 先空两行
			builder.WriteString("\n\n")
			tb.Render()
		}

		// 如果下载速度为0, 剩余下载时间未知, 则用 - 代替
		var leftStr string
		left := status.TimeLeft()
		if left < 0 {
			leftStr = "-"
		} else {
			leftStr = left.String()
		}

		fmt.Fprintf(builder, dtu.PrintFormat, dtu.taskInfo.Id(),
			converter.ConvertFileSize(status.Downloaded(), 2),
			converter.ConvertFileSize(status.TotalSize(), 2),
			converter.ConvertFileSize(status.SpeedsPerSecond(), 2),
			status.TimeElapsed()/1e7*1e7, leftStr,
		)

		// Execute joins progress callbacks before printing the final result.
		fmt.Print(builder.String())
	})

	der.OnExecute(func() {
		if dtu.Cfg.IsTest {
			fmt.Printf("[%s] 测试下载开始\n\n", dtu.taskInfo.Id())
		}
	})

	err = der.ExecuteWithContext(ctx)
	if err != nil && dtu.OnTransferError != nil {
		dtu.OnTransferError(err)
	}
	fmt.Print("\n")

	if err != nil {
		return err
	}

	// 下载成功
	if !dtu.Cfg.IsTest {
		if dtu.IsExecutedPermission {
			err = file.Chmod(0766)
			if err != nil {
				fmt.Printf("[%s] 警告, 加执行权限错误: %s\n", dtu.taskInfo.Id(), err)
			}
		}

		fmt.Printf("[%s] 下载完成, 保存位置: %s\n", dtu.taskInfo.Id(), dtu.SavePath)
	} else {
		fmt.Printf("[%s] 测试下载结束\n", dtu.taskInfo.Id())
	}

	return nil
}

func (dtu *DownloadTaskUnit) config() *pcsconfig.PCSConfig {
	if dtu != nil && dtu.Config != nil {
		return dtu.Config
	}
	return pcsconfig.Config
}

// LastFailedResult returns the terminal failure result recorded by OnFailed.
func (dtu *DownloadTaskUnit) LastFailedResult() *taskframework.TaskUnitRunResult {
	if dtu == nil {
		return nil
	}
	return dtu.lastFailedResult
}

func newPanHTTPClient(cfg *pcsconfig.PCSConfig) *requester.HTTPClient {
	client := cfg.PanHTTPClient()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// 去掉 Referer
		if !cfg.EnableHTTPS {
			req.Header.Del("Referer")
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	client.SetTimeout(6 * time.Minute)
	client.SetKeepAlive(true)
	return client
}

// panHTTPClient 获取包含特定User-Agent的HTTPClient
func (dtu *DownloadTaskUnit) panHTTPClient() *requester.HTTPClient {
	if dtu != nil && dtu.Config != nil {
		client := newPanHTTPClient(dtu.Config)
		client.SetCookiejar(nil)
		return client
	}
	panClientOnce.Do(func() {
		panClient = newPanHTTPClient(pcsconfig.Config)
	})
	client := *panClient
	client.SetCookiejar(nil)
	return &client
}

func (dtu *DownloadTaskUnit) handleError(result *taskframework.TaskUnitRunResult) {
	if dtu.Context != nil && dtu.Context.Err() != nil {
		result.NeedRetry = false
		return
	}
	result.NeedRetry = downloadNeedsRetry(result.Err)
}

func downloadNeedsRetry(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, downloader.ErrCheckpointSave) || errors.Is(err, downloader.ErrProgressCallback) || errors.Is(err, downloader.ErrEventCallback) {
		return false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	if pcsErr, ok := err.(pcserror.Error); ok {
		if pcsErr.GetErrType() == pcserror.ErrTypeRemoteError {
			switch pcsErr.GetRemoteErrCode() {
			case -9, 31045, 31066, 31297: // Pan missing file, or PCS missing user/file.
				return false
			}
		}
		// PCS errors expose their underlying cause through GetError.
		if cause := pcsErr.GetError(); cause != nil {
			return downloadNeedsRetry(cause)
		}
		return true
	}
	if composite, ok := err.(interface{ Unwrap() []error }); ok {
		// Every failure must be retryable; choosing the first PCS error
		// would make the result depend on the ordering of joined causes.
		retry := false
		for _, cause := range composite.Unwrap() {
			if cause == nil {
				continue
			}
			if !downloadNeedsRetry(cause) {
				return false
			}
			retry = true
		}
		return retry
	}
	if cause := errors.Unwrap(err); cause != nil {
		return downloadNeedsRetry(cause)
	}
	return true
}

func (dtu *DownloadTaskUnit) execPanDownload(dlink string, result *taskframework.TaskUnitRunResult, okPtr *bool) {
	dtu.verboseInfof("[%s] 获取到下载链接: %s\n", dtu.taskInfo.Id(), dlink)

	client := dtu.panHTTPClient()
	if dtu.PCS == nil {
		result.ResultMessage = StrDownloadInitError
		result.Err = errors.New("download task has no account client")
		return
	}
	var newCookieJar http.CookieJar
	if cookieJar := dtu.PCS.GetClient().Jar; cookieJar != nil {
		var err error
		newCookieJar, err = cloneJarFromHost(cookieJar, dtu.PCS.URL().Host, dlink)
		if err != nil {
			result.ResultMessage = StrDownloadInitError
			result.Err = err
			dtu.handleError(result)
			return
		}
	}
	client.SetCookiejar(newCookieJar)
	err := dtu.download(dlink, client)
	if err != nil {
		result.ResultMessage = StrDownloadFailed
		result.Err = err
		dtu.handleError(result)
		return
	}
	*okPtr = true
}

func (dtu *DownloadTaskUnit) locateDownload(result *taskframework.TaskUnitRunResult) (ok bool) {
	ctx := dtu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := dtu.config()
	rawDlinks, err := GetLocateDownloadLinksWithConfig(ctx, dtu.PCS, dtu.PcsPath, cfg)
	if err != nil {
		result.ResultMessage = StrDownloadGetDlinkFailed
		result.Err = err
		dtu.handleError(result)
		return
	}
	if len(rawDlinks) == 0 {
		result.Err = errors.New("download link list is empty")
		return
	}

	// 更新链接的协议
	// 跳过nb.cache这种还没有证书的
	if dtu.DlinkPrefer < 0 {
		dtu.DlinkPrefer = 0
	}
	if dtu.DlinkPrefer >= len(rawDlinks) {
		dtu.DlinkPrefer = len(rawDlinks) - 1
	}
	raw_dlink := rawDlinks[dtu.DlinkPrefer]
	if strings.HasPrefix(raw_dlink.Host, "nb.cache") && dtu.DlinkPrefer < len(rawDlinks)-1 {
		raw_dlink = rawDlinks[dtu.DlinkPrefer+1]
	}
	FixHTTPLinkURLWithHTTPS(raw_dlink, cfg.EnableHTTPS)
	dlink := raw_dlink.String()

	dtu.execPanDownload(dlink, result, &ok)
	return
}

func (dtu *DownloadTaskUnit) pcsOrStreamingDownload(mode DownloadMode, result *taskframework.TaskUnitRunResult) (ok bool) {
	dfunc := func(downloadURL string, jar http.CookieJar) error {
		client := dtu.config().PCSHTTPClient()
		client.SetCookiejar(jar)
		client.SetKeepAlive(true)
		client.SetTimeout(10 * time.Minute)

		return dtu.download(downloadURL, client)
	}

	var err error
	switch mode {
	case DownloadModePCS:
		err = dtu.PCS.DownloadFile(dtu.PcsPath, dfunc)
	case DownloadModeStreaming:
		err = dtu.PCS.DownloadStreamFile(dtu.PcsPath, dfunc)
	default:
		panic("unreachable")
	}

	if err != nil {
		result.ResultMessage = StrDownloadFailed
		result.Err = err
		dtu.handleError(result)
		return
	}
	return true // 下载成功
}

// checkFileValid 检测文件有效性
func (dtu *DownloadTaskUnit) checkFileValid(result *taskframework.TaskUnitRunResult) (ok bool) {
	ctx := dtu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	defer func() {
		if err := ctx.Err(); err != nil {
			ok = false
			if !errors.Is(result.Err, err) {
				result.Err = errors.Join(result.Err, err)
			}
			result.ResultMessage = "文件校验已中断"
			result.NeedRetry, result.NeedNextdindex = false, false
		}
	}()
	if ctx.Err() != nil {
		return
	}
	if dtu.Cfg.IsTest {
		fmt.Printf("[%s] 跳过文件有效性检验\n", dtu.taskInfo.Id())
		return true
	}
	fi, err := os.Stat(dtu.SavePath)
	if err != nil {
		result.ResultMessage = StrDownloadChecksumFailed
		result.Err = err
		dtu.handleError(result)
		return
	}
	if !fi.Mode().IsRegular() {
		result.ResultMessage = StrDownloadChecksumFailed
		result.Err = &os.PathError{Op: "validate", Path: dtu.SavePath, Err: errors.New("target is not a regular file")}
		dtu.handleError(result)
		return
	}
	if fi.Size() != dtu.FileInfo.Size {
		result.ResultMessage = StrDownloadCheckLengthFailed
		result.Err = fmt.Errorf("%w: got %d, want %d", ErrDownloadLengthMismatch, fi.Size(), dtu.FileInfo.Size)
		result.NeedNextdindex = true
		result.NeedRetry = true
		dtu.IsOverwrite = true
		return
	}
	if dtu.NoCheck {
		// 不检测文件有效性
		fmt.Printf("[%s] 跳过文件有效性检验\n", dtu.taskInfo.Id())
		return true
	}

	if dtu.FileInfo.Size >= 128*converter.MB {
		// 大文件, 输出一句提示消息
		fmt.Printf("[%s] 开始检验文件有效性, 请稍候...\n", dtu.taskInfo.Id())
	}

	// 就在这里处理校验出错
	err = CheckFileValidWithContext(ctx, dtu.SavePath, dtu.FileInfo)
	if err != nil {
		result.ResultMessage = StrDownloadChecksumFailed
		result.Err = err
		switch err {
		case ErrDownloadNotSupportChecksum:
			// 文件不支持校验
			result.ResultMessage = fmt.Sprintf("跳过摘要校验: %v", err)
			result.Err = nil
			fmt.Printf("[%s] 检验文件有效性: %s\n", dtu.taskInfo.Id(), err)
			return true
		case ErrDownloadFileBanned:
			// 违规文件
			result.NeedRetry = false
			return
		case ErrDownloadChecksumFailed:
			// 校验失败, 需要重新下载
			result.NeedRetry = true
			// 设置允许覆盖
			dtu.IsOverwrite = true
			return
		default:
			result.NeedRetry = false
			return
		}
	}

	fmt.Printf("[%s] 检验文件有效性成功: %s\n", dtu.taskInfo.Id(), dtu.SavePath)
	return true
}

func (dtu *DownloadTaskUnit) OnRetry(lastRunResult *taskframework.TaskUnitRunResult) {
	// 输出错误信息
	if lastRunResult.Err == nil {
		// result中不包含Err, 忽略输出
		fmt.Printf("[%s] %s, 重试 %d/%d\n", dtu.taskInfo.Id(), lastRunResult.ResultMessage, dtu.taskInfo.Retry(), dtu.taskInfo.MaxRetry())
		return
	}
	fmt.Printf("[%s] %s, %s, 重试 %d/%d\n", dtu.taskInfo.Id(), lastRunResult.ResultMessage, lastRunResult.Err, dtu.taskInfo.Retry(), dtu.taskInfo.MaxRetry())
}

func (dtu *DownloadTaskUnit) OnSuccess(lastRunResult *taskframework.TaskUnitRunResult) {
}

func (dtu *DownloadTaskUnit) OnFailed(lastRunResult *taskframework.TaskUnitRunResult) {
	dtu.lastFailedResult = lastRunResult
	// 失败
	if lastRunResult.Err == nil {
		// result中不包含Err, 忽略输出
		fmt.Printf("[%s] %s\n", dtu.taskInfo.Id(), lastRunResult.ResultMessage)
		return
	}
	fmt.Printf("[%s] %s, %s\n", dtu.taskInfo.Id(), lastRunResult.ResultMessage, lastRunResult.Err)
}

func (dtu *DownloadTaskUnit) OnComplete(lastRunResult *taskframework.TaskUnitRunResult) {
}

func (dtu *DownloadTaskUnit) RetryWait() time.Duration {
	return pcsfunctions.RetryWait(dtu.taskInfo.Retry())
}

func createEmptyDownloadFile(filename string, overwrite bool, mtime *time.Time) (err error) {
	if err := os.MkdirAll(filepath.Dir(filename), 0777); err != nil {
		return err
	}
	// Empty files bypass the HTTP downloader, but must share its checkpoint
	// lease before creating or truncating the same output.
	checkpoint, err := filelock.CanonicalPath(filename + DownloadSuffix)
	if err != nil {
		return err
	}
	lease, err := filelock.TryLock(checkpoint + ".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	flags := os.O_CREATE | os.O_WRONLY | os.O_EXCL
	if overwrite {
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	file, err := os.OpenFile(filename, flags, 0666)
	if err != nil {
		if !overwrite && os.IsExist(err) {
			info, statErr := os.Stat(filename)
			if statErr != nil {
				return statErr
			}
			if info.Mode().IsRegular() {
				return nil
			}
			return &os.PathError{Op: "create", Path: filename, Err: errors.New("target is not a regular file")}
		}
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	// Keep the checkpoint lease through metadata changes too. Skipped existing
	// files return above, so their timestamps and saved ranges stay untouched.
	if mtime != nil {
		if err := os.Chtimes(filename, *mtime, *mtime); err != nil {
			return err
		}
	}
	// The old ranges no longer describe the now-empty output. Retain the
	// independent lease through cleanup, as the HTTP downloader does.
	if err := os.Remove(checkpoint); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (dtu *DownloadTaskUnit) Run() (result *taskframework.TaskUnitRunResult) {
	result = &taskframework.TaskUnitRunResult{}
	ctx := dtu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		result.Err = ctx.Err()
		return
	}
	// 获取文件信息
	var err error
	if dtu.FileInfo == nil || dtu.taskInfo.Retry() > 0 {
		// 没有获取文件信息
		// 如果是动态添加的下载任务, 是会写入文件信息的
		// 如果该任务重试过, 则应该再获取一次文件信息
		dtu.FileInfo, err = dtu.PCS.FilesDirectoriesMetaWithContext(ctx, dtu.PcsPath)
		if err != nil {
			// 如果不是未登录或文件不存在, 则不重试
			result.ResultMessage = "获取下载路径信息错误"
			result.Err = err
			dtu.handleError(result)
			return
		}
	}
	if err := ctx.Err(); err != nil {
		result.Err = err
		return
	}

	// 输出文件信息
	fmt.Print("\n")
	fmt.Printf("[%s] ----\n%s\n", dtu.taskInfo.Id(), dtu.FileInfo.String())

	// 如果是一个目录, 将子文件和子目录加入队列
	if dtu.FileInfo.Isdir {
		if !dtu.Cfg.IsTest { // 测试下载, 不建立空目录
			if err := os.MkdirAll(dtu.SavePath, 0777); err != nil {
				result.ResultMessage = StrDownloadInitError
				result.Err = err
				dtu.handleError(result)
				return
			}
		}

		// 获取该目录下的文件列表
		//fileList, err := dtu.PCS.FilesDirectoriesList(dtu.PcsPath, baidupcs.DefaultOrderOptions)
		//if err != nil {
		//	result.ResultMessage = "获取目录信息错误"
		//	result.Err = err
		//	result.NeedRetry = true
		//	return
		//}
		//
		//for k := range fileList {
		//	// 添加子任务
		//	subUnit := *dtu
		//	newCfg := *dtu.Cfg
		//	subUnit.Cfg = &newCfg
		//	subUnit.FileInfo = fileList[k] // 保存文件信息
		//	subUnit.PcsPath = fileList[k].Path
		//	subUnit.SavePath = filepath.Join(dtu.SavePath, fileList[k].Filename) // 保存位置
		//
		//	// 加入父队列
		//	info := dtu.ParentTaskExecutor.Append(&subUnit, dtu.taskInfo.MaxRetry())
		//	fmt.Printf("[%s] 加入下载队列: %s\n", info.Id(), fileList[k].Path)
		//}
		//
		result.Succeed = true // 执行成功
		return
	}

	if dtu.FileInfo.Size == 0 && !dtu.ProbeOnly {
		if !dtu.Cfg.IsTest {
			var mtime *time.Time
			if dtu.ModifyMTime {
				requested := time.Unix(dtu.FileInfo.Mtime, 0)
				mtime = &requested
			}
			if err := createEmptyDownloadFile(dtu.SavePath, dtu.IsOverwrite, mtime); err != nil {
				result.ResultMessage = StrDownloadInitError
				result.Err = err
				dtu.handleError(result)
				return
			}
		}
		result.Succeed = true // 执行成功
		return
	}

	fmt.Printf("[%s] 准备下载: %s\n", dtu.taskInfo.Id(), dtu.PcsPath)

	if !dtu.ProbeOnly && !dtu.Cfg.IsTest && !dtu.IsOverwrite {
		exists, err := FileExistWithError(dtu.SavePath)
		if err != nil {
			result.ResultMessage = StrDownloadInitError
			result.Err = err
			dtu.handleError(result)
			return
		}
		if exists {
			fmt.Printf("[%s] 文件已经存在: %s, 跳过...\n", dtu.taskInfo.Id(), dtu.SavePath)
			result.Succeed = true
			return
		}
	}

	if !dtu.Cfg.IsTest {
		// 不是测试下载, 输出下载路径
		fmt.Printf("[%s] 将会下载到路径: %s\n\n", dtu.taskInfo.Id(), dtu.SavePath)
	}

	var ok bool
	// 获取下载链接
	switch dtu.DownloadMode {
	case DownloadModeLocate:
		ok = dtu.locateDownload(result)
	case DownloadModePCS, DownloadModeStreaming:
		ok = dtu.pcsOrStreamingDownload(dtu.DownloadMode, result)
	}

	if !ok {
		// 以上执行不成功, 返回
		return result
	}
	if dtu.ProbeOnly {
		result.Succeed = true
		return result
	}

	// 检测文件有效性
	ok = dtu.checkFileValid(result)
	if !ok {
		if result.NeedNextdindex == true {
			dtu.DlinkPrefer += 1
		}
		// 校验不成功, 返回结果
		return result
	}
	dtu.completeDownload(result)
	return
}

// completeDownload publishes success only after requested metadata is applied.
func (dtu *DownloadTaskUnit) completeDownload(result *taskframework.TaskUnitRunResult) {
	if dtu.Context != nil && dtu.Context.Err() != nil {
		result.ResultMessage = "下载已中断"
		result.Err = errors.Join(result.Err, dtu.Context.Err())
		dtu.handleError(result)
		return
	}
	if !dtu.Cfg.IsTest && dtu.ModifyMTime {
		mtime := time.Unix(dtu.FileInfo.Mtime, 0)
		if err := os.Chtimes(dtu.SavePath, mtime, mtime); err != nil {
			result.ResultMessage = "更新下载文件时间失败"
			result.Err = err
			dtu.handleError(result)
			return
		}
	}
	// 统计下载
	dtu.DownloadStatistic.AddTotalSize(dtu.FileInfo.Size)
	// 下载成功
	result.Succeed = true
}
