package webplayer

import (
	_ "embed"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"audiostream/internal/logx"
)

//go:embed mediaseek.ps1
var seekScript string

//go:embed mediavolume.ps1
var volumeScript string

func ExecuteSeek(positionMs int64) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		log.Printf("[MediaSeek] PowerShell 不可用，无法 seek")
		return
	}

	// 命令文本为纯常量脚本（经 stdin 递交，argv 全字面量），进度值走环境变量
	// 数据通道（对子进程是数据而非代码）：网络来源的数值不参与任何命令构建。
	// 脚本内 [long]$env:AUDIOSTREAM_SEEK_MS 读取。
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.Stdin = strings.NewReader(seekScript)
	cmd.Env = append(os.Environ(), "AUDIOSTREAM_SEEK_MS="+strconv.FormatInt(positionMs, 10))
	logx.Debugf("media", "[MediaSeek] 执行 seek: positionMs=%d", positionMs)

	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Printf("[MediaSeek] 执行 seek 失败 (pos=%dms): %v, out: %s", positionMs, err, string(out))
		return
	}
	log.Printf("[MediaSeek] seek 到 %dms", positionMs)
}

func ExecuteSetVolume(volume int) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		log.Printf("[MediaSeek] PowerShell 不可用，无法设置音量")
		return
	}
	vol := volume
	if vol < 0 {
		vol = 0
	} else if vol > 100 {
		vol = 100
	}
	logx.Debugf("media", "[MediaSeek] 设置音量: 请求=%d, 钳制后=%d", volume, vol)

	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "-")
	cmd.Stdin = strings.NewReader(volumeScript)
	cmd.Env = append(os.Environ(), "AUDIOSTREAM_VOLUME="+strconv.Itoa(vol))
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("[MediaSeek] 设置音量失败: %v, out: %s", err, string(out))
	} else {
		log.Printf("[MediaSeek] 音量已设置为 %d: %s", vol, string(out))
	}
}
