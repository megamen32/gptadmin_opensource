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
		state := systray.AddMenuItem("GPTAdmin · Checking…", "")
		state.Disable()
		off := systray.AddMenuItem("Hide indicator", "Keep GPTAdmin running")
		// Returning from onReady releases the Linux D-Bus menu for consumers.
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for n := 0; active(); n++ {
				if n%15 == 0 || (runtime.GOOS == "linux" && n == 1) {
					// Linux exports the item concurrently with onReady. Refresh after export.
					if n == 1 {
						systray.SetIcon(icon())
					}
					s := "GPTAdmin · " + status()
					state.SetTitle(s)
					systray.SetTooltip(s)
					systray.SetTitle("GPTAdmin")
					fallback(s)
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
