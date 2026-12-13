package downloader

import (
	"context"
	"errors"
	"fmt"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsverbose"
	"github.com/qjfoidnh/BaiduPCS-Go/requester/transfer"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

var (
	//ErrNoWokers no workers
	ErrNoWokers = errors.New("no workers")
)

type (
	//Monitor 线程监控器
	Monitor struct {
		workers         WorkerList
		grow            func(int) *Worker  // new ranged worker within the current grant
		pendingRanges   transfer.RangeList // Saved ranges waiting for a worker.
		status          *transfer.DownloadStatus
		instanceState   *InstanceState
		completed       chan struct{}
		err             error
		resetController *ResetController
		isReloadWorker  bool //是否重载worker, 单线程模式不重载
		paused          atomic.Bool
		scheduleMu      sync.Mutex // Serializes control transitions and scheduling.
		stopped         bool       // Protected by scheduleMu; no new work after shutdown.
		running         bool       // Workers have been attached to the execution context.

		// 临时变量
		lastAvaliableIndex int
	}

	// RangeWorkerFunc 遍历workers的函数
	RangeWorkerFunc func(key int, worker *Worker) bool
)

// NewMonitor 初始化Monitor
func NewMonitor() *Monitor {
	monitor := &Monitor{}
	monitor.completed = make(chan struct{})
	return monitor
}

func (mt *Monitor) lazyInit() {
	if mt.workers == nil {
		mt.workers = make(WorkerList, 0, 100)
	}
	if mt.status == nil {
		mt.status = transfer.NewDownloadStatus()
	}
	if mt.resetController == nil {
		mt.resetController = NewResetController(80)
	}
}

// InitMonitorCapacity 初始化workers, 用于Append
func (mt *Monitor) InitMonitorCapacity(capacity int) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	mt.workers = make(WorkerList, 0, capacity)
	mt.pendingRanges = nil
}

// Append 增加Worker
func (mt *Monitor) Append(worker *Worker) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if worker == nil {
		return
	}
	mt.workers = append(mt.workers, worker)
}

// SetWorkers 设置workers, 此操作会覆盖原有的workers
func (mt *Monitor) SetWorkers(workers WorkerList) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	mt.workers = workers
}

// SetStatus 设置DownloadStatus
func (mt *Monitor) SetStatus(status *transfer.DownloadStatus) {
	mt.status = status
}

// SetInstanceState 设置状态
func (mt *Monitor) SetInstanceState(instanceState *InstanceState) {
	mt.instanceState = instanceState
}

// Status 返回DownloadStatus
func (mt *Monitor) Status() *transfer.DownloadStatus {
	return mt.status
}

// Err 返回遇到的错误
func (mt *Monitor) Err() error {
	return mt.err
}

// CompletedChan 获取completed chan
func (mt *Monitor) CompletedChan() <-chan struct{} {
	return mt.completed
}

// GetAvailableWorker 获取空闲的worker
func (mt *Monitor) GetAvailableWorker() *Worker {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	return mt.availableWorkerLocked()
}

func (mt *Monitor) availableWorkerLocked() *Worker {
	workerCount := len(mt.workers)
	for i := mt.lastAvaliableIndex; i < mt.lastAvaliableIndex+workerCount; i++ {
		index := i % workerCount
		worker := mt.workers[index]
		// Cancellation is terminal for a request, but its byte range may still
		// be unfinished. Reassigning that worker would discard the old range.
		if r := worker.GetRange(); worker.Completed() && r != nil && r.Len() <= 0 {
			mt.lastAvaliableIndex = index
			return worker
		}
	}
	return nil
}

// GetAllWorkersRange 获取所有worker的范围
func (mt *Monitor) GetAllWorkersRange() transfer.RangeList {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	return mt.workerRangesLocked()
}

func (mt *Monitor) workerRangesLocked() transfer.RangeList {
	allWorkerRanges := make(transfer.RangeList, 0, len(mt.workers)+len(mt.pendingRanges))
	for _, worker := range mt.workers {
		allWorkerRanges = append(allWorkerRanges, worker.GetRange())
	}
	return append(allWorkerRanges, mt.pendingRanges...)
}

// saveCheckpoint never certifies bytes that are only in the output's write
// cache. Downloader workers share one output and its write mutex.
func (mt *Monitor) saveCheckpoint() error {
	return mt.checkpoint(nil)
}

// last is local to the monitor's periodic loop. A retry wait or pause with
// no committed bytes can reuse the last durable state. Final saves always
// flush, even when the last periodic save saw the same offset.
func (mt *Monitor) checkpoint(last *int64) error {
	if mt.instanceState == nil || !mt.instanceState.checkSaveFile() {
		return nil
	}
	if mt.status == nil {
		return fmt.Errorf("%w: %w: missing download status", ErrCheckpointSave, ErrResumeFileMismatch)
	}
	if last != nil && *last == mt.status.Downloaded() {
		if err := mt.instanceState.verifyCheckpoint(); err != nil {
			return fmt.Errorf("%w: %w", ErrCheckpointSave, err)
		}
		return nil
	}
	// Keep range assignment and the generator position consistent for Put.
	// Payload writes only need to wait for Sync and the copy in flushRanges.
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	ranges, done, err := mt.flushRanges()
	if err != nil {
		return err
	}
	if err := mt.instanceState.Put(&transfer.DownloadInstanceInfo{DownloadStatus: mt.status, Ranges: ranges}); err != nil {
		return err
	}
	if last != nil {
		*last = done
	}
	return nil
}

func (mt *Monitor) flushRanges() (transfer.RangeList, int64, error) {
	if len(mt.workers) != 0 {
		worker := mt.workers[0]
		if worker.writeMu != nil {
			worker.writeMu.Lock()
			defer worker.writeMu.Unlock()
		}
		if file, ok := worker.writerAt.(interface{ Sync() error }); ok {
			if err := file.Sync(); err != nil {
				return nil, 0, fmt.Errorf("%w: %w", ErrCheckpointSave, err)
			}
		}
	}
	// Marshal a detached range snapshot: workers can advance the live ranges
	// after a completed write while this goroutine serializes the checkpoint.
	ranges := mt.workerRangesLocked()
	for i, r := range ranges {
		if r != nil {
			ranges[i] = &transfer.Range{Begin: r.LoadBegin(), End: r.LoadEnd()}
		}
	}
	return ranges, mt.status.Downloaded(), nil
}

// NumLeftWorkers 剩余的worker数量
func (mt *Monitor) NumLeftWorkers() (num int) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	for _, worker := range mt.workers {
		if !worker.Completed() {
			num++
		}
	}
	return
}

// SetReloadWorker 是否重载worker
func (mt *Monitor) SetReloadWorker(b bool) {
	mt.isReloadWorker = b
}

// IsLeftWorkersAllFailed 剩下的线程是否全部失败
func (mt *Monitor) IsLeftWorkersAllFailed() bool {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	failedNum := 0
	for _, worker := range mt.workers {
		if worker.Completed() {
			continue
		}

		if !worker.Failed() {
			return false
		}
		failedNum++
	}
	return failedNum != 0
}

func (mt *Monitor) allWorkersCompleted() bool {
	completeNum := 0
	for _, worker := range mt.workers {
		switch worker.GetStatus().StatusCode() {
		case StatusCodeInternalError:
			mt.err = worker.Err()
			if mt.err == nil {
				mt.err = errors.New("download worker failed")
			}
			return true
		case StatusCodeCanceled:
			if worker.acceptRanges == "" || worker.GetRange().Len() > 0 {
				mt.err = context.Canceled
				return true
			}
			completeNum++
		case StatusCodeSucceeded:
			completeNum++
		}
	}
	gen := mt.status.RangeListGen()
	return completeNum == len(mt.workers) && len(mt.pendingRanges) == 0 && (gen == nil || gen.IsDone())
}

// ResetFailedAndNetErrorWorkers 重试失败、网络错误和限流的worker
func (mt *Monitor) ResetFailedAndNetErrorWorkers() {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped || mt.paused.Load() {
		return
	}
	for k := range mt.workers {
		if !mt.resetController.CanReset() {
			continue
		}

		switch mt.workers[k].GetStatus().StatusCode() {
		case StatusCodeNetError, StatusCodeTooManyConnections:
			// Throttled responses need the normal retry path too: a single
			// worker does not enter the dynamic reload branch.
			pcsverbose.Verbosef("DEBUG: monitor: ResetFailedAndNetErrorWorkers: reset retryable response worker, id: %d\n", mt.workers[k].id)
			goto reset
		case StatusCodeFailed:
			pcsverbose.Verbosef("DEBUG: monitor: ResetFailedAndNetErrorWorkers: reset StatusCodeFailed worker, id: %d\n", mt.workers[k].id)
			goto reset
		default:
			continue
		}

	reset:
		if mt.workers[k].tryReset() {
			mt.resetController.AddResetNum()
		}
	}
}

// RangeWorker 遍历worker
func (mt *Monitor) RangeWorker(f RangeWorkerFunc) {
	mt.scheduleMu.Lock()
	workers := mt.workers.Duplicate()
	mt.scheduleMu.Unlock()
	// Callbacks may pause or resume the monitor; invoke them without the
	// scheduling lock and keep iteration stable across worker sorting.
	for k := range workers {
		if !f(k, workers[k]) {
			break
		}
	}
}

// Pause 暂停所有的下载
func (mt *Monitor) Pause() {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped {
		return
	}
	mt.paused.Store(true)
	for k := range mt.workers {
		mt.workers[k].Pause()
	}
}

// Resume 恢复所有的下载
func (mt *Monitor) Resume() {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped {
		return
	}
	mt.paused.Store(false)
	for k := range mt.workers {
		mt.workers[k].resume(mt.running)
	}
}

// availableOrGrow is called with scheduleMu held and work ready to assign.
// Never take capacity from a worker with a pending or throttled range.
func (mt *Monitor) availableOrGrow() *Worker {
	if idle := mt.availableWorkerLocked(); idle != nil {
		return idle
	}
	if !mt.running || mt.grow == nil || len(mt.workers) == 0 {
		return nil
	}
	for _, w := range mt.workers {
		if w.retryBlocked() || w.status.StatusCode() == StatusCodeTooManyConnections {
			return nil
		}
	}
	w := mt.grow(len(mt.workers))
	if w != nil {
		w.parentCtx = mt.workers[0].parentCtx
		w.finished = mt.workers[0].finished
		w.SetDownloadStatus(mt.status)
		mt.workers = append(mt.workers, w)
		mt.isReloadWorker = true
	}
	return w
}

// TryAddNewWork assigns one unclaimed range if the request budget allows.
func (mt *Monitor) TryAddNewWork() {
	mt.tryAddNewWork()
}

func (mt *Monitor) tryAddNewWork() bool {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped || mt.paused.Load() {
		return false
	}
	if mt.status == nil {
		return false
	}
	gen := mt.status.RangeListGen()
	if len(mt.pendingRanges) == 0 && (gen == nil || gen.IsDone()) {
		return false
	}

	if !mt.resetController.CanReset() { //能否建立新连接
		return false
	}

	availableWorker := mt.availableOrGrow()
	if availableWorker == nil {
		return false
	}

	// 有空闲的range, 执行
	var r *transfer.Range
	if len(mt.pendingRanges) != 0 {
		r = mt.pendingRanges[0]
		mt.pendingRanges[0] = nil
		mt.pendingRanges = mt.pendingRanges[1:]
	} else {
		_, r = gen.GenRange()
	}
	if r == nil {
		// 没有range了
		return false
	}

	availableWorker.SetRange(r)
	availableWorker.ClearStatus()

	mt.resetController.AddResetNum()
	pcsverbose.Verbosef("MONITOR: worker[%d] add new range: %s\n", availableWorker.ID(), r.ShowDetails())
	availableWorker.runAsync()
	return true
}

// DynamicSplitWorker 动态分配线程
func (mt *Monitor) DynamicSplitWorker(worker *Worker) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped || mt.paused.Load() || worker.retryBlocked() {
		return
	}
	if !mt.resetController.CanReset() {
		return
	}
	// A split must observe the byte offset after any in-flight write has
	// committed its progress, and cannot shrink a write already in progress.
	if worker.writeMu != nil {
		worker.writeMu.Lock()
		defer worker.writeMu.Unlock()
	}

	switch worker.status.StatusCode() {
	case StatusCodeDownloading, StatusCodeFailed, StatusCodeNetError:
	//pass
	default:
		return
	}

	workerRange := worker.GetRange()

	begin := workerRange.LoadBegin()
	end := workerRange.LoadEnd()
	if begin < 0 || end <= begin {
		return
	}
	// Both endpoints can be valid while their sum exceeds int64. The remaining
	// length fits once the non-negative, ordered interval has been validated.
	middle := begin + (end-begin)/2

	if end-middle < MinParallelSize/5 { // 如果线程剩余的下载量太少, 不分配空闲线程
		return
	}

	availableWorker := mt.availableOrGrow()
	if availableWorker == nil || worker == availableWorker {
		return
	}
	availableWorker.SetRange(&transfer.Range{Begin: middle, End: end})
	availableWorker.ClearStatus()

	workerRange.StoreEnd(middle)

	mt.resetController.AddResetNum()
	pcsverbose.Verbosef("MONITOR: worker duplicated: %d <- %d\n", availableWorker.ID(), worker.ID())
	availableWorker.runAsync()
}

// ResetWorker 重设长时间无响应, 和下载速度为 0 的 Worker
func (mt *Monitor) ResetWorker(worker *Worker) {
	mt.scheduleMu.Lock()
	defer mt.scheduleMu.Unlock()
	if mt.stopped || mt.paused.Load() {
		return
	}
	if !mt.resetController.CanReset() { //达到最大重载次数
		return
	}

	if worker.Completed() {
		return
	}

	// 忽略正在写入数据到硬盘的
	// 过滤速度有变化的线程
	status := worker.GetStatus()
	speeds := worker.GetSpeedsPerSecond()
	if speeds != 0 {
		return
	}

	switch status.StatusCode() {
	case StatusCodeInternalError: // fatal errors must reach completion checks
		return
	case StatusCodeInit, StatusCodePending, StatusCodeReseted:
		fallthrough
	case StatusCodeWaitToWrite, StatusCodeRateLimited: // 等待磁盘或限速额度
		fallthrough
	case StatusCodePaused: // 已暂停
		// 忽略, 返回
		return
	}

	// 重设连接
	if worker.tryReset() {
		mt.resetController.AddResetNum()
		pcsverbose.Verbosef("MONITOR: worker[%d] reload\n", worker.ID())
	}
}

func (mt *Monitor) prepareCompletion() {
	if mt.completed == nil {
		mt.completed = make(chan struct{})
	} else {
		select {
		case <-mt.completed:
			mt.completed = make(chan struct{})
		default:
		}
	}
}

// Execute 执行任务
func (mt *Monitor) Execute(cancelCtx context.Context) {
	mt.execute(cancelCtx, nil)
}

// A progress failure stops workers without turning a callback error into user
// cancellation. The caller joins the callback and persists its final snapshot.
func (mt *Monitor) execute(cancelCtx context.Context, progressFailed <-chan struct{}) {
	mt.prepareCompletion()
	mt.scheduleMu.Lock()
	mt.stopped = false
	mt.scheduleMu.Unlock()
	var stopWorkers context.CancelFunc
	defer func() {
		// Finish all accepted scheduling operations before waiting for workers.
		// Resume/reset calls after this point cannot race a WaitGroup wait or
		// change the range snapshot used for the final checkpoint.
		mt.scheduleMu.Lock()
		mt.stopped = true
		mt.running = false
		if stopWorkers != nil {
			stopWorkers()
		}
		mt.scheduleMu.Unlock()
		if stopWorkers != nil {
			mt.status.StopRateLimit()
			for _, worker := range mt.workers {
				worker.runWG.Wait()
			}
			if err := cancelCtx.Err(); err != nil {
				if !errors.Is(mt.err, err) {
					mt.err = errors.Join(mt.err, err)
				}
				mt.err = errors.Join(mt.err, mt.saveCheckpoint())
			}
		}
		close(mt.completed)
	}()
	if err := cancelCtx.Err(); err != nil {
		mt.err = err
		return
	}
	if len(mt.workers) == 0 {
		if mt.status != nil && mt.status.TotalSize() >= 0 && mt.status.Downloaded() == mt.status.TotalSize() && len(mt.pendingRanges) == 0 {
			if gen := mt.status.RangeListGen(); gen != nil && gen.IsDone() {
				return
			}
		}
		mt.err = ErrNoWokers
		return
	}

	mt.lazyInit()
	workerCtx, cancelWorkers := context.WithCancel(cancelCtx)
	stopWorkers = cancelWorkers
	mt.scheduleMu.Lock()
	mt.running = true
	finished := make(chan struct{}, 1)
	for _, worker := range mt.workers {
		worker.parentCtx = workerCtx
		worker.finished = finished
		worker.SetDownloadStatus(mt.status)
		worker.runAsync()
	}
	mt.scheduleMu.Unlock()

	ticker := time.NewTicker(990 * time.Millisecond)
	ticker2 := time.NewTicker(99 * time.Millisecond)
	lastCheckpoint := int64(-1)
	defer ticker.Stop()
	defer ticker2.Stop()

	//开始监控
	for {
		if err := cancelCtx.Err(); err != nil {
			mt.err = err
			return
		}
		if mt.allWorkersCompleted() {
			return
		}
		select {
		case <-progressFailed:
			return
		case <-cancelCtx.Done():
			mt.err = cancelCtx.Err()
			return
		case <-ticker.C:
			// 初始化监控工作
			mt.ResetFailedAndNetErrorWorkers()

			mt.status.UpdateSpeeds() // 更新速度

			// 保存断点信息到文件
			if err := mt.checkpoint(&lastCheckpoint); err != nil {
				mt.err = err
				return
			}

			// 不重载worker
			if !mt.isReloadWorker {
				continue
			}

			// 更新maxSpeeds
			mt.status.SetMaxSpeeds(mt.status.SpeedsPerSecond())

			// 速度减慢或者全部失败, 开始监控
			// 只有一个worker时不重设连接
			isLeftWorkersAllFailed := mt.IsLeftWorkersAllFailed()
			if mt.status.SpeedsPerSecond() < mt.status.MaxSpeeds()/6 || isLeftWorkersAllFailed {
				if isLeftWorkersAllFailed {
					pcsverbose.Verbosef("DEBUG: monitor: All workers failed\n")
				}
				mt.status.ClearMaxSpeeds() //清空最大速度的统计

				// 先进行动态分配线程
				pcsverbose.Verbosef("DEBUG: monitor: start duplicate.\n")
				mt.scheduleMu.Lock()
				sort.Sort(ByLeftDesc{mt.workers})
				mt.scheduleMu.Unlock()
				for _, worker := range mt.workers {
					//动态分配线程
					mt.DynamicSplitWorker(worker)
				}

				// 重设长时间无响应, 和下载速度为 0 的线程
				pcsverbose.Verbosef("DEBUG: monitor: start reload.\n")
				for _, worker := range mt.workers {
					mt.ResetWorker(worker)
				}
			} // end if 2
		case <-finished:
		case <-ticker2.C:
		} //end select
		// A completion may free multiple workers. The timer also picks up
		// new grants, expired reset budgets and resumes without a completion.
		for cancelCtx.Err() == nil && mt.tryAddNewWork() {
		}
	} //end for
}
