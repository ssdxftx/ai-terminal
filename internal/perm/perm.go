package perm

import "strings"

// Permission bits controlling which MCP tools a key may use.
const (
	Exec            int64 = 1 << 0
	ExecBackground  int64 = 1 << 1
	FSRead          int64 = 1 << 2
	FSWrite         int64 = 1 << 3
	FSDelete        int64 = 1 << 4
	Upload          int64 = 1 << 5
	Download        int64 = 1 << 6
	ContainerStatus int64 = 1 << 7
	ContainerReset  int64 = 1 << 8

	All int64 = Exec | ExecBackground | FSRead | FSWrite | FSDelete | Upload | Download | ContainerStatus | ContainerReset
)

// Definition describes a permission bit for the UI and API.
type Definition struct {
	Key   string   `json:"key"`
	Label string   `json:"label"`
	Bit   int64    `json:"bit"`
	Tools []string `json:"tools"`
}

// Definitions lists every permission in display order.
var Definitions = []Definition{
	{Key: "exec", Label: "执行命令", Bit: Exec, Tools: []string{"exec", "session_close", "run_code"}},
	{Key: "exec_background", Label: "后台任务", Bit: ExecBackground, Tools: []string{"exec_background", "job_status", "job_kill"}},
	{Key: "fs_read", Label: "读取文件", Bit: FSRead, Tools: []string{"fs_list", "fs_read", "fs_search"}},
	{Key: "fs_write", Label: "写入文件", Bit: FSWrite, Tools: []string{"fs_write", "fs_edit"}},
	{Key: "fs_delete", Label: "删除与移动", Bit: FSDelete, Tools: []string{"fs_delete", "fs_move"}},
	{Key: "upload", Label: "上传文件", Bit: Upload, Tools: []string{"upload_url"}},
	{Key: "download", Label: "下载与预览", Bit: Download, Tools: []string{"download_url", "preview_url", "preview_site"}},
	{Key: "container_status", Label: "查看沙箱", Bit: ContainerStatus, Tools: []string{"container_status", "container_metrics"}},
	{Key: "container_reset", Label: "重置沙箱", Bit: ContainerReset, Tools: []string{"container_reset"}},
}

var toolToBit = func() map[string]int64 {
	m := make(map[string]int64)
	for _, d := range Definitions {
		for _, t := range d.Tools {
			m[t] = d.Bit
		}
	}
	return m
}()

// BitForTool returns the permission bit required by a tool name.
func BitForTool(tool string) (int64, bool) {
	b, ok := toolToBit[tool]
	return b, ok
}

// Has reports whether perms grants all bits in need.
func Has(perms, need int64) bool {
	return perms&need == need
}

// KeysFromMask returns the permission keys enabled in a mask.
func KeysFromMask(mask int64) []string {
	out := make([]string, 0)
	for _, d := range Definitions {
		if mask&d.Bit != 0 {
			out = append(out, d.Key)
		}
	}
	return out
}

// MaskFromKeys builds a mask from permission keys, ignoring unknown keys.
func MaskFromKeys(keys []string) int64 {
	var mask int64
	for _, k := range keys {
		for _, d := range Definitions {
			if strings.EqualFold(d.Key, strings.TrimSpace(k)) {
				mask |= d.Bit
			}
		}
	}
	return mask
}
