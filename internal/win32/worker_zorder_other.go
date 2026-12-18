//go:build !windows

package win32

type ChromeWindowBounds struct {
	Left   int `json:"left"`
	Top    int `json:"top"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func SinkChromeWorkerWindow(_ ChromeWindowBounds) bool {
	return false
}
