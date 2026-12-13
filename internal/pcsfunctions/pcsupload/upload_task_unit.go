package pcsupload

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs"
	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs/pcserror"
	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsconfig"
	"github.com/qjfoidnh/BaiduPCS-Go/internal/pcsfunctions"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/checksum"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/converter"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/taskframework"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/rio"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/uploader"
	"path"
	"strings"
	"time"
)

type (
	// StepUpload 上传步骤
	StepUpload int

	// UploadTaskUnit 上传的任务单元
	UploadTaskUnit struct {
		LocalFileChecksum *checksum.LocalFileChecksum // 要上传的本地文件详情
		Step              StepUpload
		SavePath          string // 保存路径
		PrintFormat       string

		PCS               *baidupcs.BaiduPCS
		Config            *pcsconfig.PCSConfig
		UploadingDatabase *UploadingDatabase // 数据库
		Parallel          int
		IgnoreCachedMatch bool   // Caller already compared content; do not trust cached remote MD5.
		NoRapidUpload     bool   // 禁用秒传
		NoSplitFile       bool   // 禁用分片上传
		Policy            string // 上传重名文件策略

		UploadStatistic *UploadStatistic
		Context         context.Context
		Progress        func(done, total, rate int64)
		OnTransferError func(error)

		taskInfo *taskframework.TaskInfo
		panDir   string
		panFile  string
		state    *uploader.InstanceState
		// prepareResult 区分策略正常跳过与准备阶段真实失败。
		prepareResult    *taskframework.TaskUnitRunResult
		lastFailedResult *taskframework.TaskUnitRunResult
	}
)

const (
	// StepUploadInit 初始化步骤
	StepUploadInit StepUpload = iota
	// StepUploadRapidUpload 秒传步骤
	StepUploadRapidUpload
	// StepUploadUpload 正常上传步骤
	StepUploadUpload
	// JustGoon 跳过上传
	JustGoon
)

const (
	StrUploadFailed    = "上传文件失败"
	DefaultPrintFormat = "\r[%s] ↑ %s/%s %s/s in %s ............"
	DefaultContentSize = 4 * converter.KB
)

func (utu *UploadTaskUnit) saveCheckpoint() (err error) {
	err = utu.UploadingDatabase.Save()
	if err != nil && utu.OnTransferError != nil {
		// A diagnostic callback must not replace the persistence failure or
		// escape a final/cancellation callback after the uploader has joined.
		defer func() {
			if r := recover(); r != nil {
				cause, ok := r.(error)
				if !ok {
					cause = fmt.Errorf("%v", r)
				}
				err = errors.Join(err, fmt.Errorf("upload checkpoint error callback panic: %w", cause))
			}
		}()
		utu.OnTransferError(err)
	}
	return err
}

func (utu *UploadTaskUnit) SetTaskInfo(taskInfo *taskframework.TaskInfo) {
	utu.taskInfo = taskInfo
}

// prepareFile 解析文件阶段
func (utu *UploadTaskUnit) prepareFile() {
	ctx := utu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		utu.prepareResult = &taskframework.TaskUnitRunResult{ResultMessage: "用户取消上传", Err: err}
		utu.Step = JustGoon
		return
	}
	validateSource := func(cause error) bool {
		if err := utu.LocalFileChecksum.ValidateSnapshot(); err != nil {
			utu.prepareResult = &taskframework.TaskUnitRunResult{
				ResultMessage: "上传源文件状态检查失败",
				Err:           errors.Join(rio.ErrSourceChanged, err, cause),
			}
			utu.Step = JustGoon
			return false
		}
		return true
	}
	// Check before lookup, which may invalidate an existing checkpoint record.
	if !validateSource(nil) {
		return
	}
	// 解析文件保存路径
	var (
		panDir, panFile = path.Split(utu.SavePath)
	)
	utu.panDir = path.Clean(panDir)
	utu.panFile = panFile

	// 检测断点续传
	state, err := utu.verifiedResumeState(ctx)
	if err != nil {
		utu.state = nil
		utu.prepareResult = &taskframework.TaskUnitRunResult{ResultMessage: "读取上传断点失败", Err: errors.Join(err, ctx.Err())}
		utu.Step = JustGoon
		return
	}
	if !validateSource(nil) {
		return
	}
	utu.state = state
	if utu.state != nil || utu.LocalFileChecksum.LocalFileMeta.BlocksList != nil { // 读取到了断点信息
		if utu.state == nil {
			utu.state = &uploader.InstanceState{}
		}
		fmt.Printf("[%s] 检测到断点信息, 准备续传...\n", utu.taskInfo.Id())
		if utu.LocalFileChecksum.LocalFileMeta.BlocksList != nil {
			utu.Step = StepUploadRapidUpload // 带校验和的断点: 走原握手流程, 顺带秒传检测
		} else {
			utu.Step = StepUploadUpload // --norapid 断点: 免校验和, 直接继续分片上传
		}
		return
	}
	utu.state = &uploader.InstanceState{}

	if utu.LocalFileChecksum.Length >= baidupcs.RecommendedUploadSize {
		fmt.Printf("[%s] 文件超过32GB, 上传有可能失败, 建议分割文件...\n", utu.taskInfo.Id())
	}

	if utu.LocalFileChecksum.Length > baidupcs.MinCheckLeftSpaceThreshold {
		freeSpace, err := utu.PCS.SpaceLeftInfoWithContext(ctx)
		if cancelErr := ctx.Err(); cancelErr != nil {
			utu.prepareResult = &taskframework.TaskUnitRunResult{ResultMessage: "用户取消上传", Err: cancelErr}
			utu.Step = JustGoon
			return
		}
		if !validateSource(err) {
			return
		}
		if err == nil && freeSpace < utu.LocalFileChecksum.Length {
			fmt.Printf("[%s] 目标文件大小超过剩余空间, 跳过...\n", utu.taskInfo.Id())
			utu.prepareResult = &taskframework.TaskUnitRunResult{
				ResultMessage: "目标文件大小超过剩余空间",
				Err:           errors.New("目标文件大小超过百度网盘剩余空间"),
			}
			utu.Step = JustGoon
			return
		}
	}

	if utu.NoRapidUpload {
		//fmt.Printf("[%s] 注意: 跳过秒传将无法使用断点续传...\n", utu.taskInfo.Id())
		pcsError, jsonData := utu.PCS.FakeRapidUploadWithContext(ctx, utu.SavePath, utu.Policy, utu.LocalFileChecksum.Length)
		if err := ctx.Err(); err != nil {
			utu.prepareResult = &taskframework.TaskUnitRunResult{ResultMessage: "用户取消上传", Err: err}
			utu.Step = JustGoon
			return
		}
		if !validateSource(pcsError) {
			return
		}
		if pcsError != nil {
			errcode := pcsError.GetRemoteErrCode()
			policySkip := pcsError.GetErrType() == pcserror.ErrTypeRemoteError &&
				((errcode == 114514 && utu.Policy == baidupcs.SkipPolicy) ||
					(errcode == 1919810 && utu.Policy == baidupcs.RsyncPolicy))
			if !policySkip {
				fmt.Printf("[%s] 跳过秒传失败, 开始秒传...\n", utu.taskInfo.Id())
				utu.Step = StepUploadRapidUpload
				return
			} else {
				fmt.Printf("[%s] 目标文件已存在, 跳过...\n", utu.taskInfo.Id())
				utu.prepareResult = &taskframework.TaskUnitRunResult{
					Succeed:       true,
					ResultMessage: "目标文件已存在, 跳过",
					Extra:         baidupcs.SkipPolicy,
				}
				utu.Step = JustGoon
				return
			}
		}
		utu.state = &uploader.InstanceState{
			Uploadid: jsonData.UploadID,
		}
		utu.UploadingDatabase.UpdateUploading(&utu.LocalFileChecksum.LocalFileMeta, utu.state)
		if err := utu.saveCheckpoint(); err != nil {
			utu.prepareResult = &taskframework.TaskUnitRunResult{ResultMessage: "保存上传进度失败", Err: err}
			utu.Step = JustGoon
			return
		}
		utu.Step = StepUploadUpload
		return
	}

	// 秒传不分文件大小一律进行
	utu.Step = StepUploadRapidUpload
}

// rapidUpload 执行秒传
func (utu *UploadTaskUnit) rapidUpload() (isContinue bool, result *taskframework.TaskUnitRunResult) {
	utu.Step = StepUploadRapidUpload

	// TODO: 建立一个通过百度错误码判断重试的函数
	result = &taskframework.TaskUnitRunResult{}
	ctx := utu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		result.ResultMessage, result.Err = "用户取消上传", err
		return
	}
	validateSource := func() bool {
		if err := utu.LocalFileChecksum.ValidateSnapshot(); err != nil {
			result.ResultMessage = "上传源文件状态检查失败"
			result.Err = errors.Join(rio.ErrSourceChanged, err)
			result.NeedRetry = false
			return false
		}
		return true
	}

	local := utu.LocalFileChecksum
	needDigest := len(local.MD5) != md5.Size || len(local.SliceMD5) != md5.Size
	blockSize := getBlockSize(local.Length)
	// The precreate request needs every block digest. Overlap the initial
	// scan with the independent directory lookup, never with a remote write.
	// Keep results private until both operations and the snapshot check pass.
	var hashed chan struct{}
	var computed checksum.LocalFileChecksum
	var hashErr error
	if needDigest && len(local.BlocksList) == 0 && local.Length > blockSize {
		computed = *local
		hashCtx, cancel := context.WithCancel(ctx)
		hashed = make(chan struct{})
		go func() {
			defer close(hashed)
			hashErr = computed.SumUploadWithContext(hashCtx, blockSize)
		}()
		defer func() { cancel(); <-hashed }()
	}
	fdl, pcsError := utu.PCS.CacheFilesDirectoriesListWithContext(ctx, utu.panDir, baidupcs.DefaultOrderOptions)
	if err := ctx.Err(); err != nil {
		result.ResultMessage, result.Err = "用户取消上传", err
		return
	}
	if !validateSource() {
		result.Err = errors.Join(pcsError, result.Err)
		return
	}
	if pcsError != nil {
		switch pcsError.GetErrType() {
		case pcserror.ErrTypeRemoteError:
			switch pcsError.GetRemoteErrCode() {
			case 31066, -9:
			// file does not exist
			// 不缓存文件夹
			default:
				// 其他百度服务器错误, 不重试
				result.ResultMessage = "获取文件列表错误"
				result.Err = pcsError
				return
			}
		default:
			// 未知错误, 重试
			result.ResultMessage = "获取文件列表错误"
			result.NeedRetry = true
			result.Err = pcsError
			return
		}
	}

	fmt.Printf("[%s] 开始计算文件元信息, 请稍候...\n", utu.taskInfo.Id())

	// 经测试, 文件的 crc32 值并非秒传文件所必需
	if needDigest {
		switch {
		case hashed != nil:
			<-hashed
			if hashErr == nil && ctx.Err() == nil {
				local.LocalFileMeta = computed.LocalFileMeta
			}
		case len(local.BlocksList) == 0:
			hashErr = local.SumUploadWithContext(ctx, blockSize)
		default:
			hashErr = local.SumWithContext(ctx, checksum.CHECKSUM_MD5|checksum.CHECKSUM_SLICE_MD5)
		}
		if err := errors.Join(hashErr, ctx.Err()); err != nil {
			// 不重试
			result.ResultMessage = "计算文件秒传信息错误"
			result.Err = err
			return
		}
	}

	// 检测缓存, 通过文件的md5值判断本地文件和网盘文件是否一样
	if fdl != nil {
		for _, fd := range fdl {
			if fd.Filename == utu.panFile {
				cachedMatch := false
				if !utu.IgnoreCachedMatch && !fd.Isdir && len(fd.MD5) == hex.EncodedLen(md5.Size) {
					decodedMD5, err := hex.DecodeString(fd.MD5)
					cachedMatch = err == nil && utu.LocalFileChecksum.LocalFileMeta.EqualLengthMD5(&checksum.LocalFileMeta{Length: fd.Size, MD5: decodedMD5})
				}
				if utu.Policy == baidupcs.SkipPolicy || cachedMatch {
					fmt.Printf("[%s] 目标文件, %s, 已存在, 跳过...\n", utu.taskInfo.Id(), utu.SavePath)
					result.Succeed = true // 成功
					return
				}
			}
		}
	}

	uk, pcsError := utu.PCS.CacheUKWithContext(ctx)
	if err := ctx.Err(); err != nil {
		result.ResultMessage, result.Err = "用户取消上传", err
		return
	}
	if !validateSource() {
		result.Err = errors.Join(pcsError, result.Err)
		return
	}
	if pcsError != nil {
		result.ResultMessage = "获取用户uk错误, 请确保登录信息包含了STOKEN"
		result.Err = pcsError
		return
	}
	currentTime := time.Now().Unix()
	offset, err := creaetDataOffset(hex.EncodeToString(utu.LocalFileChecksum.MD5), uk, currentTime, utu.LocalFileChecksum.Length, DefaultContentSize)
	if err != nil {
		result.ResultMessage = "计算文件偏移量错误"
		result.Err = err
		return
	}
	dataContent, dataLength, err := utu.LocalFileChecksum.GetSliceDataContent(offset, DefaultContentSize)
	if err != nil {
		result.ResultMessage = "读取随机文件子片段错误"
		result.Err = err
		return
	}
	b64Content := strings.TrimRight(base64.StdEncoding.EncodeToString(dataContent), "=")

	if len(utu.LocalFileChecksum.BlocksList) == 0 {
		fmt.Printf("[%s] 开始计算文件分块md5, 请稍候...\n", utu.taskInfo.Id())
		err = utu.LocalFileChecksum.CalculateChunkedSumWithContext(ctx, blockSize)
		if err != nil {
			// 不重试
			result.ResultMessage = "计算文件分块md5出错"
			result.Err = err
			return
		}
	}

	if !validateSource() {
		return
	}
	pcsError, jsonData := utu.PCS.RapidUploadWithContext(ctx, utu.SavePath, utu.Policy, utu.state.Uploadid, hex.EncodeToString(utu.LocalFileChecksum.MD5),
		hex.EncodeToString(utu.LocalFileChecksum.SliceMD5), b64Content, fmt.Sprint(utu.LocalFileChecksum.CRC32),
		offset, dataLength, utu.LocalFileChecksum.Length, currentTime, utu.LocalFileChecksum.BlocksList)
	if err := ctx.Err(); err != nil {
		result.ResultMessage, result.Err = "用户取消上传", err
		return
	}
	if !validateSource() {
		result.Err = errors.Join(pcsError, result.Err)
		return
	}
	if pcsError == nil {
		if jsonData.ReturnType == 2 {
			fmt.Printf("[%s] 秒传成功, 保存到网盘路径: %s\n\n", utu.taskInfo.Id(), utu.SavePath)
			// 统计
			utu.UploadStatistic.AddTotalSize(utu.LocalFileChecksum.Length)
			result.Succeed = true // 成功
			return
		}
	} else {
		// 判断配额是否已满
		result.ResultMessage, result.Err = StrUploadFailed, pcsError
		switch pcsError.GetErrType() {
		// 远程服务器错误
		case pcserror.ErrTypeRemoteError:
			switch pcsError.GetRemoteErrCode() {
			case 31112: //exceed quota
				result.ResultMessage = "秒传失败, 超出配额, 网盘容量已满"
			case 114514:
				// 自定义错误码, 仅在skip策略下出现
				result.ResultMessage = StrUploadFailed
				result.Err = pcsError
				if utu.Policy == baidupcs.SkipPolicy {
					result.Succeed = true
					result.Extra = baidupcs.SkipPolicy
					result.Err = nil
					result.ResultMessage = fmt.Sprintf("%s 目标已存在, 跳过", utu.SavePath)
				}
				result.NeedRetry = false
				return
			case 1919810:
				// 自定义错误码, 仅在rsync策略下出现
				if utu.Policy == baidupcs.RsyncPolicy {
					result.Succeed = true
					result.Extra = baidupcs.SkipPolicy
					result.Err = nil
					result.ResultMessage = fmt.Sprintf("%s 目标大小未发生改变, 跳过", utu.SavePath)
				}
				result.NeedRetry = false
				return
			}
		}
		return
	}

	fmt.Printf("[%s] 开始上传文件...\n\n", utu.taskInfo.Id())

	// The handshake may renew an existing session. The response validator
	// already fills an omitted ID from the existing session when permitted.
	utu.state.Uploadid = jsonData.UploadID

	utu.UploadingDatabase.UpdateUploading(&utu.LocalFileChecksum.LocalFileMeta, utu.state)
	if err := utu.saveCheckpoint(); err != nil {
		result.ResultMessage, result.Err = "保存上传进度失败", err
		return
	}
	isContinue = true
	return
}

func (utu *UploadTaskUnit) config() *pcsconfig.PCSConfig {
	if utu != nil && utu.Config != nil {
		return utu.Config
	}
	return pcsconfig.Config
}

// LastFailedResult returns the terminal failure result recorded by OnFailed.
func (utu *UploadTaskUnit) LastFailedResult() *taskframework.TaskUnitRunResult {
	if utu == nil {
		return nil
	}
	return utu.lastFailedResult
}

// upload 上传文件
func (utu *UploadTaskUnit) upload() (result *taskframework.TaskUnitRunResult) {
	utu.Step = StepUploadUpload

	blockSize := getBlockSize(utu.LocalFileChecksum.Length)

	muer := uploader.NewMultiUploader(NewPCSUploadWithConfig(utu.PCS, utu.SavePath, utu.Config), rio.NewFileReaderAtLen64(utu.LocalFileChecksum.GetFile()), &uploader.MultiUploaderConfig{
		Parallel:       utu.Parallel,
		BlockSize:      blockSize,
		MaxRate:        utu.config().MaxUploadRate,
		Policy:         utu.Policy,
		ValidateSource: utu.LocalFileChecksum.ValidateSnapshot,
	}, utu.SavePath)

	// 设置断点续传
	if utu.state != nil {
		muer.SetInstanceState(utu.state)
	}

	// 注册上传器, 供优雅退出时停止; 函数结束时注销
	RegisterActiveUploader(muer)
	defer UnregisterActiveUploader(muer)
	if utu.Context != nil {
		stop := context.AfterFunc(utu.Context, muer.Cancel)
		defer stop()
		if utu.Context.Err() != nil {
			muer.Cancel()
		}
	}

	return utu.executeUploader(muer)
}

// singleUploadPCSError permits policy skips through ordinary wrappers, but not
// through multiple causes or a PCS error carrying an underlying failure.
func singleUploadPCSError(err error) bool {
	for err != nil {
		if pcsErr, ok := err.(pcserror.Error); ok {
			return pcsErr.GetError() == nil
		}
		if composite, ok := err.(interface{ Unwrap() []error }); ok {
			causes := composite.Unwrap()
			if len(causes) != 1 {
				return false
			}
			err = causes[0]
			continue
		}
		err = errors.Unwrap(err)
	}
	return false
}

// executeUploader binds task results and persisted progress to the transfer.
func (utu *UploadTaskUnit) executeUploader(muer *uploader.MultiUploader) (result *taskframework.TaskUnitRunResult) {
	var checkpointErr error // Status callbacks are joined before final callbacks.
	saveProgress := func() error {
		if utu.state == nil || utu.state.Uploadid == "" {
			return nil
		}
		utu.UploadingDatabase.UpdateUploading(&utu.LocalFileChecksum.LocalFileMeta, muer.InstanceState())
		return utu.saveCheckpoint()
	}
	muer.OnUploadStatusEvent(func(status uploader.Status, updateChan <-chan struct{}) {
		if utu.Progress != nil {
			utu.Progress(status.Uploaded(), status.TotalSize(), status.SpeedsPerSecond())
		}
		select {
		case <-updateChan:
			if err := saveProgress(); err != nil {
				checkpointErr = err
				muer.Cancel()
				return
			}
		default:
		}

		fmt.Printf(utu.PrintFormat, utu.taskInfo.Id(),
			converter.ConvertFileSize(status.Uploaded(), 2),
			converter.ConvertFileSize(status.TotalSize(), 2),
			converter.ConvertFileSize(status.SpeedsPerSecond(), 2),
			status.TimeElapsed(),
		)
	})

	// result
	result = &taskframework.TaskUnitRunResult{}
	muer.OnCancel(func() {
		fmt.Printf("\n")
		fmt.Printf("[%s] 上传已取消, 保存上传进度...\n", utu.taskInfo.Id())
		saveErr := errors.Join(checkpointErr, saveProgress())
		var cancelErr error
		if utu.Context != nil {
			cancelErr = utu.Context.Err()
		}
		if saveErr != nil {
			// Checkpoint failure may internally stop the uploader. Only add
			// cancellation when the task's actual context was canceled.
			result.ResultMessage, result.Err = "保存上传进度失败", errors.Join(cancelErr, saveErr)
			return
		}
		if cancelErr == nil {
			cancelErr = context.Canceled
		}
		result.ResultMessage, result.Err = "用户取消上传", cancelErr
	})
	muer.OnSuccess(func() {
		if checkpointErr != nil {
			result.ResultMessage, result.Err = "保存上传进度失败", checkpointErr
			return
		}
		fmt.Printf("\n")
		utu.UploadingDatabase.Delete(&utu.LocalFileChecksum.LocalFileMeta) // 删除
		if err := utu.saveCheckpoint(); err != nil {
			result.ResultMessage, result.Err = "清理上传进度失败", err
			return
		}
		fmt.Printf("[%s] 上传文件成功, 保存到网盘路径: %s\n", utu.taskInfo.Id(), utu.SavePath)
		utu.UploadStatistic.AddTotalSize(utu.LocalFileChecksum.Length)
		result.Succeed = true
	})
	muer.OnError(func(err error) {
		if checkpointErr != nil {
			result.ResultMessage, result.Err = "保存上传进度失败", errors.Join(err, checkpointErr)
			return
		}
		if errors.Is(err, rio.ErrSourceChanged) || errors.Is(err, uploader.ErrSourceRead) || errors.Is(err, uploader.ErrProgressCallback) || errors.Is(err, uploader.ErrEventCallback) || errors.Is(err, uploader.ErrPartRetryExhausted) {
			if saveErr := saveProgress(); saveErr != nil {
				result.ResultMessage, result.Err = "保存上传进度失败", errors.Join(err, saveErr)
				return
			}
			result.ResultMessage, result.Err = "读取上传源文件失败", err
			if errors.Is(err, uploader.ErrProgressCallback) {
				result.ResultMessage = "上传进度回调失败"
			}
			if errors.Is(err, uploader.ErrEventCallback) {
				result.ResultMessage = "上传事件回调失败"
			}
			if errors.Is(err, uploader.ErrPartRetryExhausted) {
				result.ResultMessage = "上传分片重试次数已耗尽，已保存进度"
			}
			return
		}
		var pcsError pcserror.Error
		if !errors.As(err, &pcsError) {
			// 未知错误类型 (非预期的)
			// 不重试
			result.ResultMessage = "上传文件错误"
			result.Err = err
			return
		}

		// 默认需要重试
		result.NeedRetry = true
		result.Err = err
		allowPolicySkip := singleUploadPCSError(err)

		switch pcsError.GetErrType() {
		case pcserror.ErrTypeRemoteError:
			// 远程百度服务器的错误
			switch pcsError.GetRemoteErrCode() {
			case 114514:
				// 自定义错误码, 仅在skip策略下出现
				result.ResultMessage = StrUploadFailed
				if utu.Policy == baidupcs.SkipPolicy && allowPolicySkip {
					result.Succeed = true
					result.Extra = baidupcs.SkipPolicy
					result.Err = nil
					result.ResultMessage = fmt.Sprintf("%s 目标已存在, 跳过", utu.SavePath)
				}
				result.NeedRetry = false
				return
			case 1919810:
				// 自定义错误码, 仅在rsync策略下出现
				result.ResultMessage = StrUploadFailed
				if utu.Policy == baidupcs.RsyncPolicy && allowPolicySkip {
					result.Succeed = true
					result.Extra = baidupcs.SkipPolicy
					result.Err = nil
					result.ResultMessage = fmt.Sprintf("%s 目标大小未发生改变, 跳过", utu.SavePath)
				}
				result.NeedRetry = false
				return
			case 31363:
				// block miss in superfile2, 上传状态过期
				// 需要重试的
				utu.UploadingDatabase.Delete(&utu.LocalFileChecksum.LocalFileMeta)
				if saveErr := utu.saveCheckpoint(); saveErr != nil {
					result.ResultMessage, result.Err = "清理上传进度失败", errors.Join(err, saveErr)
					result.NeedRetry = false
					return
				}

				result.ResultMessage = StrUploadFailed
				result.Err = fmt.Errorf("上传状态过期, 重新上传: %w", err)
			case 31061:
				// 已存在重名文件, 不重试
				result.ResultMessage = StrUploadFailed
				if utu.Policy == baidupcs.SkipPolicy && allowPolicySkip {
					result.Succeed = true
					result.Extra = baidupcs.SkipPolicy
					result.Err = nil
					result.ResultMessage = fmt.Sprintf("%s 目标已存在, 跳过", utu.SavePath)
				}
				result.NeedRetry = false
				return
			default:
				result.ResultMessage = StrUploadFailed
			}
		case pcserror.ErrTypeNetError:
			// 网络错误
			result.ResultMessage = StrUploadFailed
			if strings.Contains(pcsError.GetError().Error(), "413 Request Entity Too Large") {
				// 请求实体过大
				// 不重试
				result.NeedRetry = false
				return
			}
		default:
			result.ResultMessage = StrUploadFailed
			result.NeedRetry = false
		}
		return
	})
	if executeErr := muer.ExecuteWithError(); errors.Is(executeErr, uploader.ErrEventCallback) {
		result.Succeed, result.NeedRetry = false, false
		if !errors.Is(result.Err, executeErr) {
			result.Err = errors.Join(result.Err, executeErr)
		}
	}

	return
}

func (utu *UploadTaskUnit) OnRetry(lastRunResult *taskframework.TaskUnitRunResult) {
	// 输出错误信息
	if lastRunResult.Err == nil {
		// result中不包含Err, 忽略输出
		fmt.Printf("[%s] %s, 重试 %d/%d\n", utu.taskInfo.Id(), lastRunResult.ResultMessage, utu.taskInfo.Retry(), utu.taskInfo.MaxRetry())
		return
	}
	fmt.Printf("[%s] %s, %s, 重试 %d/%d\n", utu.taskInfo.Id(), lastRunResult.ResultMessage, lastRunResult.Err, utu.taskInfo.Retry(), utu.taskInfo.MaxRetry())
}

func (utu *UploadTaskUnit) OnSuccess(lastRunResult *taskframework.TaskUnitRunResult) {
}

func (utu *UploadTaskUnit) OnFailed(lastRunResult *taskframework.TaskUnitRunResult) {
	utu.lastFailedResult = lastRunResult
	// 失败
	if lastRunResult.Err == nil {
		// result中不包含Err, 忽略输出
		fmt.Printf("[%s] %s\n", utu.taskInfo.Id(), lastRunResult.ResultMessage)
		return
	}
	fmt.Printf("[%s] %s, %s\n", utu.taskInfo.Id(), lastRunResult.ResultMessage, lastRunResult.Err)
}

func (utu *UploadTaskUnit) OnComplete(lastRunResult *taskframework.TaskUnitRunResult) {
}

func (utu *UploadTaskUnit) RetryWait() time.Duration {
	return pcsfunctions.RetryWait(utu.taskInfo.Retry())
}

func (utu *UploadTaskUnit) runPreparedStep() *taskframework.TaskUnitRunResult {
	if utu.prepareResult != nil {
		return utu.prepareResult
	}
	return &taskframework.TaskUnitRunResult{
		ResultMessage: StrUploadFailed,
		Err:           errors.New("上传准备阶段未生成结果"),
	}
}

func (utu *UploadTaskUnit) Run() (result *taskframework.TaskUnitRunResult) {
	ctx := utu.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return &taskframework.TaskUnitRunResult{ResultMessage: "用户取消上传", Err: err}
	}
	fmt.Printf("[%s] 准备上传: %s\n", utu.taskInfo.Id(), utu.LocalFileChecksum.Path)

	err := utu.LocalFileChecksum.OpenPath()
	if err != nil {
		fmt.Printf("[%s] 文件不可读, 错误信息: %s, 跳过...\n", utu.taskInfo.Id(), err)
		return &taskframework.TaskUnitRunResult{
			ResultMessage: "文件不可读",
			Err:           err,
		}
	}
	defer utu.LocalFileChecksum.Close() // 关闭文件
	// OpenPath refreshes the current file size; cached metadata may be zero
	// for a new task or may describe a file that has since changed.
	if utu.LocalFileChecksum.Length > baidupcs.MaxUploadSize {
		fmt.Printf("[%s] 文件大小超过128G, 无法上传, 跳过...\n", utu.taskInfo.Id())
		return &taskframework.TaskUnitRunResult{
			ResultMessage: "文件大小超过128G, 无法上传",
			Err: fmt.Errorf(
				"文件 %s 大小超过128G",
				utu.LocalFileChecksum.Path,
			),
		}
	}

	// 准备文件
	utu.prepareFile()

	switch utu.Step {
	case StepUploadRapidUpload:
		goto stepUploadRapidUpload
	case StepUploadUpload:
		goto stepUploadUpload
	case JustGoon:
		return utu.runPreparedStep()
	}

stepUploadRapidUpload:
	// 秒传
	{
		isContinue, rapidUploadResult := utu.rapidUpload()
		if !isContinue {
			// 不继续, 返回秒传的结果
			return rapidUploadResult
		}
	}

stepUploadUpload:
	// 正常上传流程
	uploadResult := utu.upload()

	return uploadResult
}
