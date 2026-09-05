$ErrorActionPreference = 'SilentlyContinue'
# 音量值由调用方经环境变量 AUDIOSTREAM_VOLUME 传入（数据通道，非命令文本）。
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Devices.Midi.Internal.MidiSrv,Windows.Devices.Midi,ContentType=WindowsRuntime]
$as = [Windows.Media.Devices.AudioDeviceController,Windows.Media.Devices,ContentType=WindowsRuntime]
try {
  $ep = [Windows.Media.Devices.AudioDeviceController]::GetDefaultAudioRenderEndpoint()
  $ep2 = $ep.GetAwaiter().GetResult()
  $vc = $ep2.GetVolumeControl()
  $vc2 = $vc.GetAwaiter().GetResult()
  $vc2.SetVolume([int]$env:AUDIOSTREAM_VOLUME)
  Write-Output "ok"
} catch {
  Write-Output $_.Exception.Message
  exit 1
}
