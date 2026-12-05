//go:build windows

package media

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SupportsHEVCHardware reports whether Media Foundation decodes HEVC on the
// GPU: the HEVC Video Extension's decoder is installed and the default
// adapter has an HEVC decode profile.
func SupportsHEVCHardware() bool { return hevcHardware() }

// SupportsAV1Hardware is false on Windows whatever the GPU: DASH reaches
// Media Foundation through bridges that carry H.264 and HEVC only.
func SupportsAV1Hardware() bool { return false }

// SABRSupportsAV1 reports whether a YouTube SABR stream in AV1 plays: the
// AV1 Video Extension's decoder is installed and the default adapter has an
// AV1 decode profile. AV1 goes through the muxed fMP4 bridge (sabrPlan).
func SABRSupportsAV1() bool { return av1Hardware() }

var av1Hardware = sync.OnceValue(func() bool {
	var ok bool
	runInMTA(func() {
		ok = mfDecoderInstalled(mfVideoFormatAV1) && d3d11DecodeProfile(d3d11DecoderProfileAV1Profile0)
	})
	return ok
})

var hevcHardware = sync.OnceValue(func() bool {
	var ok bool
	runInMTA(func() {
		ok = mfDecoderInstalled(mfVideoFormatHEVC) &&
			(d3d11DecodeProfile(d3d11DecoderProfileHEVCMain) || d3d11DecodeProfile(d3d11DecoderProfileHEVCMain10))
	})
	return ok
})

var (
	dllD3D11              = syscall.NewLazyDLL("d3d11.dll")
	procD3D11CreateDevice = dllD3D11.NewProc("D3D11CreateDevice")
	procMFTEnumEx         = dllMFPlat.NewProc("MFTEnumEx")
	procCoTaskMemFree     = dllOle32.NewProc("CoTaskMemFree")

	// mfapi.h and d3d11.h.
	mftCategoryVideoDecoder        = mfGUID{0xd6c02d4b, 0x6833, 0x45b4, [8]byte{0x97, 0x1a, 0x05, 0xa4, 0xb0, 0x4b, 0xab, 0x91}}
	mfVideoFormatHEVC              = mfGUID{0x43564548, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}} // 'HEVC'
	iidD3D11VideoDevice            = mfGUID{0x10ec4d5b, 0x975a, 0x4689, [8]byte{0xb9, 0xe4, 0xd0, 0xaa, 0xc3, 0x0f, 0xe3, 0x33}}
	d3d11DecoderProfileHEVCMain    = mfGUID{0x5b11d51b, 0x2f4c, 0x4452, [8]byte{0xbc, 0xc3, 0x09, 0xf2, 0xa1, 0x16, 0x0c, 0xc0}}
	mfVideoFormatAV1               = mfGUID{0x31305641, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xaa, 0x00, 0x38, 0x9b, 0x71}} // 'AV01'
	d3d11DecoderProfileAV1Profile0 = mfGUID{0xb8be4ccb, 0xcf53, 0x46ba, [8]byte{0x8d, 0x59, 0xd6, 0xb8, 0xa6, 0xda, 0x5d, 0x2a}}
	d3d11DecoderProfileHEVCMain10  = mfGUID{0x107af0e0, 0xef1a, 0x4d19, [8]byte{0xab, 0xa8, 0x67, 0xa1, 0x63, 0x07, 0x3d, 0x13}}
)

// mfDecoderInstalled reports whether a video decoder MFT takes subtype. It
// finds the Store's codec extensions as Media Foundation playback does.
func mfDecoderInstalled(subtype mfGUID) bool {
	if ensureMF() != nil || procMFTEnumEx.Find() != nil || procCoTaskMemFree.Find() != nil {
		return false
	}
	const flags = 0x1 | 0x2 | 0x4 | 0x40 // SYNCMFT | ASYNCMFT | HARDWARE | SORTANDFILTER
	input := struct{ major, sub mfGUID }{mfMediaTypeVideo, subtype}
	var activates uintptr
	var n uint32
	// The x64 ABI passes the 16-byte category GUID by reference.
	hr, _, _ := procMFTEnumEx.Call(uintptr(unsafe.Pointer(&mftCategoryVideoDecoder)), flags,
		uintptr(unsafe.Pointer(&input)), 0, uintptr(unsafe.Pointer(&activates)), uintptr(unsafe.Pointer(&n)))
	if mfFailed(hr) || activates == 0 {
		return false
	}
	for i := range uintptr(n) {
		activate := *(*uintptr)(unsafe.Add(mfCPtr(activates), i*unsafe.Sizeof(uintptr(0))))
		mfRelease(&activate)
	}
	procCoTaskMemFree.Call(activates)
	return n > 0
}

// d3d11DecodeProfile reports whether the default adapter's video device
// lists profile.
func d3d11DecodeProfile(profile mfGUID) bool {
	if procD3D11CreateDevice.Find() != nil {
		return false
	}
	const driverHardware, videoSupport, sdkVersion = 1, 0x800, 7
	var device uintptr
	hr, _, _ := procD3D11CreateDevice.Call(0, driverHardware, 0, videoSupport, 0, 0, sdkVersion,
		uintptr(unsafe.Pointer(&device)), 0, 0)
	if mfFailed(hr) || device == 0 {
		return false
	}
	defer mfRelease(&device)
	var video uintptr
	if hr := mfCall(device, 0, uintptr(unsafe.Pointer(&iidD3D11VideoDevice)), uintptr(unsafe.Pointer(&video))); mfFailed(hr) || video == 0 {
		return false
	}
	defer mfRelease(&video)
	// ID3D11VideoDevice: GetVideoDecoderProfileCount at 11, GetVideoDecoderProfile at 12.
	count := uint32(mfCall(video, 11))
	for i := range count {
		var got mfGUID
		if hr := mfCall(video, 12, uintptr(i), uintptr(unsafe.Pointer(&got))); !mfFailed(hr) && got == profile {
			return true
		}
	}
	return false
}

// hevcProductID is "HEVC Video Extensions from Device Manufacturer", the free
// Store listing of Microsoft's HEVC decoder.
const hevcProductID = "9N4WGH0Z6VHQ"

// hevcInstalledScript looks for the free package by its exact name: the paid
// listing's is Microsoft.HEVCVideoExtensions, which a wildcard took for the
// free one even when it failed its license check (#84).
const hevcInstalledScript = `if (Get-AppxPackage -Name 'Microsoft.HEVCVideoExtension') { 'installed' } else { 'missing' }`

// hevcRemoveScript removes this user's HEVC extensions, the paid and the free
// one, for an install to replace one Windows refused. No admin rights needed.
const hevcRemoveScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try { Get-AppxPackage -Name 'Microsoft.HEVCVideoExtension*' | Remove-AppxPackage; 'done' } catch { 'error 0x{0:X8}' -f $_.Exception.HResult }
`

// hevcAddScript deploys a downloaded package. AppX deployment needs neither
// the Store nor the Windows Update service.
const hevcAddScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try { Add-AppxPackage -Path %s; 'done' } catch { 'error 0x{0:X8}' -f $_.Exception.HResult }
`

// hevcStoreScript asks the Store's own AppInstallManager to install the
// product, for when the download above fails. It prints progress N, then done
// or error CODE.
const hevcStoreScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try {
  $id = '` + hevcProductID + `'
  Add-Type -AssemblyName System.Runtime.WindowsRuntime
  $asTask = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`" + `1' })[0]
  function Await($op, [Type]$t) { $task = $asTask.MakeGenericMethod($t).Invoke($null, @($op)); $task.Wait(-1) | Out-Null; $task.Result }
  $null = [Windows.ApplicationModel.Store.Preview.InstallControl.AppInstallManager, Windows.ApplicationModel.Store.Preview, ContentType = WindowsRuntime]
  $m = New-Object Windows.ApplicationModel.Store.Preview.InstallControl.AppInstallManager
  if (-not (Await ($m.GetIsAppAllowedToInstallAsync($id)) ([bool]))) { 'error notallowed'; exit 1 }
  $items = Await ($m.StartProductInstallAsync($id, '', 'MyDouyin', '', $null)) ([System.Collections.Generic.IReadOnlyList[Windows.ApplicationModel.Store.Preview.InstallControl.AppInstallItem]])
  if ($items.Count -eq 0) { 'error noitems'; exit 1 }
  $deadline = (Get-Date).AddMinutes(10)
  while ((Get-Date) -lt $deadline) {
    $active = $false; $completed = $false; $last = ''; $pct = 0
    foreach ($it in $items) {
      $st = $it.GetCurrentStatus()
      switch ($st.InstallState.ToString()) {
        'Completed' { $completed = $true }
        'Error' { $last = '0x{0:X8}' -f $st.ErrorCode.HResult }
        'Canceled' { $last = 'canceled' }
        default { $active = $true; $pct = [Math]::Max($pct, [int]$st.PercentComplete) }
      }
    }
    if (-not $active) {
      if ($completed) { 'done'; exit 0 }
      "error $last"; exit 1
    }
    "progress $pct"
    Start-Sleep -Milliseconds 500
  }
  'error timeout'; exit 1
} catch {
  'error 0x{0:X8}' -f $_.Exception.HResult; exit 1
}
`

// InstallHEVC installs Microsoft's free HEVC Video Extension and reports its
// progress (0-100). already is true when it was installed before, in which
// case a decode failure has some other cause. replace first removes the HEVC
// extensions there, for one Windows refused as unlicensed or corrupt.
//
// It downloads the package the Store would fetch straight from Microsoft's
// CDN and deploys it, so it works where the Store does not (Windows Update
// disabled, LTSC, Store blocked by policy); the Store install is the
// fallback.
func InstallHEVC(ctx context.Context, replace bool, progress func(int)) (already bool, err error) {
	if progress == nil {
		progress = func(int) {}
	}
	if replace {
		res, err := runPowerShell(ctx, hevcRemoveScript, nil)
		if err != nil {
			return false, err
		}
		if res != "done" {
			return false, fmt.Errorf("media: remove HEVC extension: %s", strings.TrimPrefix(res, "error "))
		}
	} else if res, _ := runPowerShell(ctx, hevcInstalledScript, nil); res == "installed" {
		return true, nil
	}
	downloadErr := sideloadHEVC(ctx, progress)
	if downloadErr == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	res, err := runPowerShell(ctx, hevcStoreScript, progress)
	if res == "done" {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err == nil {
		err = fmt.Errorf("Store: %s", strings.TrimPrefix(res, "error "))
	}
	return false, fmt.Errorf("media: HEVC install failed: %v; %v", downloadErr, err)
}

// sideloadHEVC downloads the newest HEVC package this Windows can run from
// Microsoft's CDN, checks it, and deploys it.
func sideloadHEVC(ctx context.Context, progress func(int)) error {
	client := &http.Client{}
	build := uint16(windows.RtlGetVersion().BuildNumber)
	f, err := resolveStorePackage(ctx, client, hevcProductID, build)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "mydouyin-hevc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, f.Name+".appxbundle")
	if err := downloadStoreFile(ctx, client, f, path, func(p int) { progress(p * 9 / 10) }); err != nil {
		return err
	}
	res, err := runPowerShell(ctx, fmt.Sprintf(hevcAddScript, "'"+strings.ReplaceAll(path, "'", "''")+"'"), nil)
	if err != nil {
		return err
	}
	if res != "done" {
		return fmt.Errorf("media: Add-AppxPackage %s: %s", f.Name, strings.TrimPrefix(res, "error "))
	}
	progress(100)
	return nil
}

// runPowerShell runs script in a hidden window, passes its "progress N"
// lines on, and returns its last other line.
func runPowerShell(ctx context.Context, script string, progress func(int)) (string, error) {
	ps := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-EncodedCommand", encodePowerShell(script))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("media: start PowerShell: %w", err)
	}
	result := ""
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if pct, ok := strings.CutPrefix(line, "progress "); ok {
			if n, err := strconv.Atoi(pct); err == nil && progress != nil {
				progress(n)
			}
			continue
		}
		if line != "" && !strings.HasPrefix(line, "#< CLIXML") && !strings.HasPrefix(line, "<Objs") {
			result = line
		}
	}
	waitErr := cmd.Wait()
	if result == "" {
		return "", fmt.Errorf("media: PowerShell exited without a result: %v", waitErr)
	}
	return result, nil
}

func encodePowerShell(script string) string {
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, r := range u {
		b[2*i], b[2*i+1] = byte(r), byte(r>>8)
	}
	return base64.StdEncoding.EncodeToString(b)
}
