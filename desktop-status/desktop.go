//go:build !android

package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"time"

	"fyne.io/systray"
)

func icon() []byte {
	im := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			if (x-16)*(x-16)+(y-16)*(y-16) < 225 {
				im.Set(x, y, color.RGBA{20, 101, 176, 255})
			}
			if (x >= 9 && x <= 16 && (y-x >= 0 && y-x <= 2 || y+x >= 30 && y+x <= 32)) || (x >= 17 && x <= 23 && y >= 20 && y <= 22) {
				im.Set(x, y, color.White)
			}
		}
	}
	var data bytes.Buffer
	png.Encode(&data, im)
	if runtime.GOOS != "windows" {
		return data.Bytes()
	}
	header := []byte{0, 0, 1, 0, 1, 0, 32, 32, 0, 0, 1, 0, 32, 0, 0, 0, 0, 0, 22, 0, 0, 0}
	binary.LittleEndian.PutUint32(header[14:], uint32(data.Len()))
	return append(header, data.Bytes()...)
}
func display(status func() string, active func() bool, hide func() error) error {
	systray.Run(func() {
		systray.SetIcon(icon())
		state := systray.AddMenuItem("BezHands · Checking…", "")
		state.Disable()
		off := systray.AddMenuItem("Hide indicator", "Keep BezHands running")
		// Returning from onReady releases the Linux D-Bus menu for consumers.
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			var lastNotification string
			for elapsed := time.Duration(0); active(); elapsed += time.Second {
				if refreshDue(elapsed, 15*time.Second, runtime.GOOS == "linux") {
					// Linux exports the item concurrently with onReady. Refresh after export.
					if elapsed == time.Second {
						systray.SetIcon(icon())
					}
					s := "BezHands · " + status()
					state.SetTitle(s)
					systray.SetTooltip(s)
					systray.SetTitle("BezHands")
					if fallback(lastNotification, s) {
						lastNotification = s
					}
				}
				select {
				case <-off.ClickedCh:
					if hide() != nil {
						state.SetTitle("Could not save setting")
					}
				case <-tick.C:
				}
			}
			systray.Quit()
		}()
	}, nil)
	return nil
}
