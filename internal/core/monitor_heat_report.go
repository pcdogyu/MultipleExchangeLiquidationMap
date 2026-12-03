package liqmap

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

const monitorHeatReportBandsSettingKey = "monitor_heat_report_visible_bands_v1"

type MonitorHeatReportBandPreferences struct {
	Bands      []int `json:"bands"`
	Configured bool  `json:"configured"`
}

func (a *App) LoadMonitorHeatReportBandPreferences() MonitorHeatReportBandPreferences {
	raw := strings.TrimSpace(a.getSetting(monitorHeatReportBandsSettingKey))
	if raw == "" {
		return MonitorHeatReportBandPreferences{Bands: []int{}, Configured: false}
	}
	var bands []int
	if err := json.Unmarshal([]byte(raw), &bands); err != nil {
		return MonitorHeatReportBandPreferences{Bands: []int{}, Configured: false}
	}
	normalized, err := normalizeMonitorHeatReportBands(bands)
	if err != nil {
		return MonitorHeatReportBandPreferences{Bands: []int{}, Configured: false}
	}
	return MonitorHeatReportBandPreferences{Bands: normalized, Configured: true}
}

func (a *App) SaveMonitorHeatReportBandPreferences(bands []int) error {
	normalized, err := normalizeMonitorHeatReportBands(bands)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	return a.setSetting(monitorHeatReportBandsSettingKey, string(raw))
}

func normalizeMonitorHeatReportBands(bands []int) ([]int, error) {
	if len(bands) > 64 {
		return nil, errors.New("too many monitor heat report bands")
	}
	seen := make(map[int]struct{}, len(bands))
	result := make([]int, 0, len(bands))
	for _, band := range bands {
		if band <= 0 || band > 10000 {
			return nil, fmt.Errorf("invalid monitor heat report band: %d", band)
		}
		if _, exists := seen[band]; exists {
			continue
		}
		seen[band] = struct{}{}
		result = append(result, band)
	}
	sort.Ints(result)
	return result, nil
}

func (a *App) TriggerMonitorHeatReportImageUpdate() (string, bool) {
	settings := a.loadSettings()
	if strings.TrimSpace(settings.TelegramBotToken) == "" || strings.TrimSpace(settings.TelegramChannel) == "" {
		return "Telegram Bot 或频道尚未配置", false
	}
	if !a.beginTelegramBundleSend() {
		return "其他 Telegram 推送正在进行，请稍后重试", false
	}
	go func() {
		defer a.endTelegramBundleSend()
		image, err := a.captureMonitorScreenshotJPEG(30)
		if err != nil {
			a.recordTelegramSendHistory("manual", 2, "monitor-30d-image", "failed", err.Error())
			return
		}
		if err := a.sendTelegramPhoto("", image); err != nil {
			a.recordTelegramSendHistory("manual", 2, "monitor-30d-image", "failed", err.Error())
			return
		}
		a.recordTelegramSendHistory("manual", 2, "monitor-30d-image", "success", "")
	}()
	return "Telegram 雷区图更新任务已启动", true
}
