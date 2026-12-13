package baidupcs

import (
	"context"
	"errors"
	"fmt"
	"github.com/olekukonko/tablewriter"
	"github.com/qjfoidnh/BaiduPCS-Go/baidupcs/pcserror"
	"github.com/qjfoidnh/BaiduPCS-Go/pcstable"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/converter"
	"github.com/qjfoidnh/BaiduPCS-Go/pcsutil/pcstime"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type (
	// OrderBy 排序字段
	OrderBy string
	// Order 升序降序
	Order string
)

const (
	// OrderByName 根据文件名排序
	OrderByName OrderBy = "name"
	// OrderByTime 根据时间排序
	OrderByTime OrderBy = "time"
	// OrderBySize 根据大小排序, 注意目录无大小
	OrderBySize OrderBy = "size"
	// OrderAsc 升序
	OrderAsc Order = "asc"
	// OrderDesc 降序
	OrderDesc Order = "desc"
)

type (
	// HandleFileDirectoryFunc 处理文件或目录的元信息, 返回值控制是否退出递归
	HandleFileDirectoryFunc func(depth int, fdPath string, fd *FileDirectory, pcsError pcserror.Error) bool

	// FileDirectory 文件或目录的元信息
	FileDirectory struct {
		FsID     int64  // fs_id
		AppID    int64  // app_id
		Path     string // 路径
		Filename string // 文件名 或 目录名
		Ctime    int64  // 创建日期
		Mtime    int64  // 修改日期
		MD5      string // md5 值
		BlockListJSON
		Size        int64  // 文件大小 (目录为0)
		Isdir       bool   // 是否为目录
		Ifhassubdir bool   // 是否含有子目录 (只对目录有效)
		PreBase     string // 真正的base目录

		Parent   *FileDirectory    // 父目录信息
		Children FileDirectoryList // 子目录信息
	}

	// FileDirectoryList FileDirectory 的 指针数组
	FileDirectoryList []*FileDirectory

	// fdJSON 用于解析远程JSON数据
	fdJSON struct {
		FsID     int64  `json:"fs_id"` // fs_id
		AppID    int64  `json:"app_id"`
		Path     string `json:"path"`            // 路径
		Filename string `json:"server_filename"` // 文件名 或 目录名
		Ctime    int64  `json:"ctime"`           // 创建日期
		Mtime    int64  `json:"mtime"`           // 修改日期
		MD5      string `json:"md5"`             // md5 值
		BlockListJSON
		Size           int64 `json:"size"` // 文件大小 (目录为0)
		IsdirInt       int8  `json:"isdir"`
		IfhassubdirInt int8  `json:"ifhassubdir"`
	}

	fdDataJSONExport struct {
		*pcserror.PCSErrInfo
		List []*fdJSON `json:"list"`
	}

	// OrderOptions 列文件/目录可选项
	OrderOptions struct {
		By    OrderBy
		Order Order
	}
)

var (
	// DefaultOrderOptions 默认的排序
	DefaultOrderOptions = &OrderOptions{
		By:    OrderByName,
		Order: OrderAsc,
	}

	defaultOrderOptionsStr = fmt.Sprint(DefaultOrderOptions)
)

// FilesDirectoriesMeta 获取单个文件/目录的元信息
func (pcs *BaiduPCS) FilesDirectoriesMeta(path string) (data *FileDirectory, pcsError pcserror.Error) {
	return pcs.FilesDirectoriesMetaWithContext(context.Background(), path)
}

// FilesDirectoriesMetaWithContext queries metadata under the caller's context.
func (pcs *BaiduPCS) FilesDirectoriesMetaWithContext(ctx context.Context, path string) (data *FileDirectory, pcsError pcserror.Error) {
	if path == "" {
		path = PathSeparator
	}

	fds, err := pcs.FilesDirectoriesBatchMetaWithContext(ctx, path)
	if err != nil {
		return nil, err
	}

	// 返回了多条元信息
	if len(fds) != 1 {
		return nil, &pcserror.PCSErrInfo{
			Operation: OperationFilesDirectoriesMeta,
			ErrType:   pcserror.ErrTypeOthers,
			Err:       errors.New("未知返回数据"),
		}
	}
	return fds[0], nil
}

// FilesDirectoriesBatchMeta 获取多个文件/目录的元信息
func (pcs *BaiduPCS) FilesDirectoriesBatchMeta(paths ...string) (data FileDirectoryList, pcsError pcserror.Error) {
	return pcs.FilesDirectoriesBatchMetaWithContext(context.Background(), paths...)
}

// FilesDirectoriesBatchMetaWithContext also cancels response body decoding.
func (pcs *BaiduPCS) FilesDirectoriesBatchMetaWithContext(ctx context.Context, paths ...string) (data FileDirectoryList, pcsError pcserror.Error) {
	// Bind response validation to the paths serialized for this request.
	paths = slices.Clone(paths)
	dataReadCloser, pcsError := pcs.PrepareFilesDirectoriesBatchMetaWithContext(ctx, paths...)
	if pcsError != nil {
		return nil, pcsError
	}

	defer dataReadCloser.Close()

	errInfo := pcserror.NewPCSErrorInfo(OperationFilesDirectoriesMeta)
	// 服务器返回数据进行处理
	jsonData := fdDataJSONExport{
		PCSErrInfo: errInfo,
	}

	pcsError = pcserror.HandleJSONParse(OperationFilesDirectoriesMeta, dataReadCloser, &jsonData)
	if err := ctx.Err(); err != nil {
		errInfo.SetNetError(err)
		return nil, errInfo
	}
	if pcsError != nil {
		return
	}

	data, pcsError = jsonData.fileDirectories(OperationFilesDirectoriesMeta)
	if pcsError != nil {
		return nil, pcsError
	}
	requested := make(map[string]int, len(paths))
	for _, p := range paths {
		requested[pathpkg.Clean(PathSeparator+p)]++
	}
	for i, file := range data {
		identity := pathpkg.Clean(PathSeparator + file.Path)
		if file.Path == "" || requested[identity] == 0 {
			return nil, &pcserror.PCSErrInfo{
				Operation: OperationFilesDirectoriesMeta,
				ErrType:   pcserror.ErrTypeOthers,
				Err:       fmt.Errorf("metadata path mismatch at index %d", i),
			}
		}
		// Preserve repeated requests and partial responses, but never accept
		// more results for a rooted path than the caller requested.
		requested[identity]--
	}
	// 修复MD5
	data.fixMD5()
	return
}

// maxListNum 单次拉取目录列表的最大条目数, 网盘 web 列表接口每页上限为 1000
const maxListNum = 1000

// fdPanJSON 用于解析 pan.baidu.com/api/list 返回的目录条目
// (字段命名与 PCS file/list 不同: 时间为 server_ctime/server_mtime, 无 app_id/ifhassubdir)
type fdPanJSON struct {
	FsID     int64  `json:"fs_id"`
	AppID    int64  `json:"app_id"`
	Path     string `json:"path"`
	Filename string `json:"server_filename"`
	Ctime    int64  `json:"server_ctime"`
	Mtime    int64  `json:"server_mtime"`
	MD5      string `json:"md5"`
	BlockListJSON
	Size           int64 `json:"size"`
	IsdirInt       int8  `json:"isdir"`
	IfhassubdirInt int8  `json:"ifhassubdir"`
}

// toFileDirectory 将 pan 接口条目转换为 FileDirectory
func (j *fdPanJSON) toFileDirectory() *FileDirectory {
	if j == nil {
		return nil
	}
	return &FileDirectory{
		FsID:          j.FsID,
		AppID:         j.AppID,
		Path:          j.Path,
		Filename:      j.Filename,
		Ctime:         j.Ctime,
		Mtime:         j.Mtime,
		MD5:           j.MD5,
		BlockListJSON: j.BlockListJSON,
		Size:          j.Size,
		Isdir:         j.IsdirInt == 1,
		Ifhassubdir:   j.IfhassubdirInt == 1,
	}
}

// fdPanListJSON 用于解析 pan.baidu.com/api/list 的整体响应
type fdPanListJSON struct {
	*pcserror.PanErrorInfo
	List []*fdPanJSON `json:"list"`
}

// FilesDirectoriesList 获取目录下的文件和目录列表
//
// 网盘 web 列表接口单页最多返回 1000 条, 这里按 page 循环分页拉取, 直至取完整个目录
// (修复 https://github.com/qjfoidnh/BaiduPCS-Go/issues/511)。
// 通过 fs_id 去重防御分页异常: 一旦出现重复条目立即终止, 避免死循环与重复数据。
func (pcs *BaiduPCS) FilesDirectoriesList(path string, options *OrderOptions) (data FileDirectoryList, pcsError pcserror.Error) {
	return pcs.filesDirectoriesList(path, options, 2000)
}

// FilesDirectoriesListWithContext applies cancellation across all pages.
func (pcs *BaiduPCS) FilesDirectoriesListWithContext(ctx context.Context, path string, options *OrderOptions) (data FileDirectoryList, pcsError pcserror.Error) {
	return pcs.filesDirectoriesListWithContext(ctx, path, options, 2000)
}

func (pcs *BaiduPCS) filesDirectoriesList(path string, options *OrderOptions, maxPage int) (data FileDirectoryList, pcsError pcserror.Error) {
	return pcs.filesDirectoriesListWithContext(context.Background(), path, options, maxPage)
}

func (pcs *BaiduPCS) filesDirectoriesListWithContext(ctx context.Context, path string, options *OrderOptions, maxPage int) (data FileDirectoryList, pcsError pcserror.Error) {
	if options == nil {
		options = DefaultOrderOptions
	}
	// A listing must use the same ordering for every page.
	order := *options
	// Size these from the first non-empty response. Most subdirectories
	// contain far fewer than a full page, especially during parallel walks.
	var seen map[int64]struct{}
	var seenPaths map[string]struct{}
	// Relative directory queries may return relative or absolute paths. Compare
	// their rooted identities while preserving the server's original spelling.
	listingRoot := pathpkg.Clean(PathSeparator + path)
	absoluteRoot := pathpkg.IsAbs(directoryCachePath(path))

	for page := 1; page <= maxPage; page++ {
		dataReadCloser, err := pcs.PrepareFilesDirectoriesListWithContext(ctx, path, &order, maxListNum, page)
		if err != nil {
			pcsError = err
			return
		}

		jsonData := fdPanListJSON{
			PanErrorInfo: pcserror.NewPanErrorInfo(OperationFilesDirectoriesList),
		}

		err = pcserror.HandleJSONParse(OperationFilesDirectoriesList, dataReadCloser, &jsonData)
		dataReadCloser.Close()
		if cancelErr := ctx.Err(); cancelErr != nil {
			jsonData.PanErrorInfo.SetNetError(cancelErr)
			return nil, jsonData.PanErrorInfo
		}
		if err != nil {
			pcsError = err
			return
		}

		if jsonData.List == nil {
			return nil, incompleteListing("missing list")
		}
		if len(jsonData.List) == 0 {
			return data, nil
		}
		if seen == nil {
			seen = make(map[int64]struct{}, len(jsonData.List))
			seenPaths = make(map[string]struct{}, len(jsonData.List))
		}

		// 转换为 FileDirectory 并按 fs_id 去重
		pageList := make(FileDirectoryList, 0, len(jsonData.List))
		for _, j := range jsonData.List {
			if j == nil || j.FsID <= 0 || j.Size < 0 || !validDirectoryFlags(j.IsdirInt, j.IfhassubdirInt) {
				return nil, incompleteListing("invalid entry")
			}
			entryPath := pathpkg.Clean(PathSeparator + j.Path)
			if j.Path == "" || pathpkg.Clean(j.Path) != j.Path || (absoluteRoot && !pathpkg.IsAbs(j.Path)) || entryPath == listingRoot || pathpkg.Dir(entryPath) != listingRoot {
				return nil, incompleteListing("entry is not a direct child of the requested directory")
			}
			if _, ok := seenPaths[entryPath]; ok {
				return nil, incompleteListing("repeated file path")
			}
			if _, ok := seen[j.FsID]; ok {
				// Partial listings must never be mistaken for a complete snapshot.
				return nil, incompleteListing("repeated file ID")
			}
			seen[j.FsID] = struct{}{}
			seenPaths[entryPath] = struct{}{}
			pageList = append(pageList, j.toFileDirectory())
		}
		// 修复MD5
		pageList.fixMD5()
		if data == nil {
			data = pageList
		} else {
			data = append(data, pageList...)
		}

		if len(jsonData.List) < maxListNum {
			return data, nil // 已取完最后一页
		}
	}
	return nil, incompleteListing("page limit reached")
}

func incompleteListing(reason string) pcserror.Error {
	return &pcserror.PanErrorInfo{Operation: OperationFilesDirectoriesList, ErrType: pcserror.ErrTypeOthers, Err: fmt.Errorf("incomplete directory listing: %s", reason)}
}

// Search 按文件名搜索文件, 不支持查找目录
func (pcs *BaiduPCS) Search(targetPath, keyword string, recursive bool) (fdl FileDirectoryList, pcsError pcserror.Error) {
	return pcs.SearchWithContext(context.Background(), targetPath, keyword, recursive)
}

// SearchWithContext cancels both the search request and response decoding.
func (pcs *BaiduPCS) SearchWithContext(ctx context.Context, targetPath, keyword string, recursive bool) (fdl FileDirectoryList, pcsError pcserror.Error) {
	if targetPath == "" {
		targetPath = PathSeparator
	}

	dataReadCloser, pcsError := pcs.PrepareSearchWithContext(ctx, targetPath, keyword, recursive)
	if pcsError != nil {
		return nil, pcsError
	}

	defer dataReadCloser.Close()

	errInfo := pcserror.NewPCSErrorInfo(OperationSearch)
	jsonData := fdDataJSONExport{
		PCSErrInfo: errInfo,
	}

	pcsError = pcserror.HandleJSONParse(OperationSearch, dataReadCloser, &jsonData)
	if err := ctx.Err(); err != nil {
		errInfo.SetNetError(err)
		return nil, errInfo
	}
	if pcsError != nil {
		return
	}
	fdl, pcsError = jsonData.fileDirectories(OperationSearch)
	if pcsError != nil {
		return nil, pcsError
	}

	// 修复MD5
	fdl.fixMD5()
	return
}

func validDirectoryFlags(dir, subdir int8) bool {
	return (dir == 0 || dir == 1) && (subdir == 0 || subdir == 1)
}

func (data *fdDataJSONExport) fileDirectories(operation string) (FileDirectoryList, pcserror.Error) {
	var files FileDirectoryList
	if data.List != nil {
		files = make(FileDirectoryList, len(data.List))
	}
	for i, file := range data.List {
		if file == nil {
			continue // The common list validation reports null entries.
		}
		if !validDirectoryFlags(file.IsdirInt, file.IfhassubdirInt) {
			return nil, &pcserror.PCSErrInfo{
				Operation: operation,
				ErrType:   pcserror.ErrTypeOthers,
				Err:       fmt.Errorf("invalid file list: invalid directory flag at index %d", i),
			}
		}
		files[i] = &FileDirectory{
			FsID: file.FsID, AppID: file.AppID,
			Path: file.Path, Filename: file.Filename,
			Ctime: file.Ctime, Mtime: file.Mtime, MD5: file.MD5,
			BlockListJSON: file.BlockListJSON, Size: file.Size,
			Isdir: file.IsdirInt == 1, Ifhassubdir: file.IfhassubdirInt == 1,
		}
	}
	if err := validateFileDirectoryList(operation, files); err != nil {
		return nil, err
	}
	return files, nil
}

func validateFileDirectoryList(operation string, files FileDirectoryList) pcserror.Error {
	for index, file := range files {
		if file == nil {
			return &pcserror.PCSErrInfo{
				Operation: operation,
				ErrType:   pcserror.ErrTypeOthers,
				Err:       fmt.Errorf("invalid file list: null entry at index %d", index),
			}
		}
		if file.Size < 0 {
			return &pcserror.PCSErrInfo{
				Operation: operation,
				ErrType:   pcserror.ErrTypeOthers,
				Err:       fmt.Errorf("invalid file list: negative size at index %d", index),
			}
		}
	}
	return nil
}

func (pcs *BaiduPCS) recurseList(path string, depth int, options *OrderOptions, prebase string, handleFileDirectoryFunc HandleFileDirectoryFunc) (fdl FileDirectoryList, ok bool) {
	fdl, pcsError := pcs.FilesDirectoriesList(path, options)
	if pcsError != nil {
		ok := handleFileDirectoryFunc(depth, path, nil, pcsError) // 传递错误
		return nil, ok
	}

	for k := range fdl {
		fdl[k].PreBase = prebase
		ok = handleFileDirectoryFunc(depth+1, fdl[k].Path, fdl[k], nil)
		if !ok {
			return
		}

		if !fdl[k].Isdir {
			continue
		}

		fdl[k].Children, ok = pcs.recurseList(fdl[k].Path, depth+1, options, filepath.Join(prebase, filepath.Base(fdl[k].Path)), handleFileDirectoryFunc)
		if !ok {
			return
		}
	}

	return fdl, true
}

// FilesDirectoriesRecurseList 递归获取目录下的文件和目录列表
func (pcs *BaiduPCS) FilesDirectoriesRecurseList(path string, options *OrderOptions, handleFileDirectoryFunc HandleFileDirectoryFunc) (data FileDirectoryList) {
	fd, pcsError := pcs.FilesDirectoriesMeta(path)
	if pcsError != nil {
		handleFileDirectoryFunc(0, path, nil, pcsError) // 传递错误
		return nil
	}

	if !fd.Isdir { // 不是一个目录
		handleFileDirectoryFunc(0, path, fd, nil)
		return FileDirectoryList{fd}
	} else if !handleFileDirectoryFunc(0, path, fd, nil) {
		return nil
	}

	data, _ = pcs.recurseList(path, 0, options, filepath.Base(path), handleFileDirectoryFunc)
	return data
}

// fixMD5 尝试修复MD5字段
// 服务器返回的MD5字段不一定正确了, 即是BlockList只有一个md5
// MD5字段使用BlockList中的md5
func (f *FileDirectory) fixMD5() {
	if len(f.BlockList) != 1 {
		return
	}
	f.MD5 = f.BlockList[0]
}

func (f *FileDirectory) String() string {
	builder := &strings.Builder{}
	tb := pcstable.NewTable(builder)
	tb.SetColumnAlignment([]int{tablewriter.ALIGN_LEFT, tablewriter.ALIGN_LEFT})

	if f.Isdir {
		tb.AppendBulk([][]string{
			[]string{"类型", "目录"},
			[]string{"目录路径", f.Path},
			[]string{"目录名称", f.Filename},
		})
	} else {
		var md5info string
		if len(f.BlockList) > 1 {
			md5info = "md5 (可能不正确)"
		} else {
			md5info = "md5 (截图请打码)"
		}
		tb.AppendBulk([][]string{
			[]string{"类型", "文件"},
			[]string{"文件路径", f.Path},
			[]string{"文件名称", f.Filename},
			[]string{"文件大小", strconv.FormatInt(f.Size, 10) + ", " + converter.ConvertFileSize(f.Size)},
			[]string{md5info, f.MD5},
		})
	}

	tb.Append([]string{"app_id", strconv.FormatInt(f.AppID, 10)})
	tb.Append([]string{"fs_id", strconv.FormatInt(f.FsID, 10)})
	tb.AppendBulk([][]string{
		[]string{"创建日期", pcstime.FormatTime(f.Ctime)},
		[]string{"修改日期", pcstime.FormatTime(f.Mtime)},
	})

	if f.Ifhassubdir {
		tb.Append([]string{"是否含有子目录", "true"})
	}

	tb.Render()
	return builder.String()
}

func (fl FileDirectoryList) fixMD5() {
	for _, v := range fl {
		v.fixMD5()
		v.MD5 = DecryptMD5(v.MD5)
	}
}

// TotalSize 获取目录下文件的总大小
func (fl FileDirectoryList) TotalSize() int64 {
	var size int64
	for k := range fl {
		if fl[k] == nil {
			continue
		}

		size += fl[k].Size

		// 递归获取
		if fl[k].Children != nil {
			size += fl[k].Children.TotalSize()
		}
	}
	return size
}

// Count 获取文件总数和目录总数
func (fl FileDirectoryList) Count() (fileN, directoryN int64) {
	for k := range fl {
		if fl[k] == nil {
			continue
		}

		if fl[k].Isdir {
			directoryN++
		} else {
			fileN++
		}

		// 递归获取
		if fl[k].Children != nil {
			fN, dN := fl[k].Children.Count()
			fileN += fN
			directoryN += dN
		}
	}
	return
}

// AllFilePaths 返回所有的网盘路径, 包括子目录
func (fl FileDirectoryList) AllFilePaths() (pcspaths []string) {
	fN, dN := fl.Count()
	pcspaths = make([]string, 0, fN+dN)
	for k := range fl {
		if fl[k] == nil {
			continue
		}

		pcspaths = append(pcspaths, fl[k].Path)

		if fl[k].Children != nil {
			pcspaths = append(pcspaths, fl[k].Children.AllFilePaths()...)
		}
	}
	return
}
