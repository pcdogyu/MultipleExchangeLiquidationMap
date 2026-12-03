package adapters

import (
	liqmap "multipleexchangeliquidationmap/internal/core"
	"multipleexchangeliquidationmap/internal/modules/monitor"
)

type monitorModuleAdapter struct {
	app *liqmap.App
}

func NewMonitor(app *liqmap.App) monitor.Services {
	return &monitorModuleAdapter{app: app}
}

func (s *monitorModuleAdapter) LoadMonitorHeatReportBandPreferences() liqmap.MonitorHeatReportBandPreferences {
	return s.app.LoadMonitorHeatReportBandPreferences()
}

func (s *monitorModuleAdapter) SaveMonitorHeatReportBandPreferences(bands []int) error {
	return s.app.SaveMonitorHeatReportBandPreferences(bands)
}

func (s *monitorModuleAdapter) TriggerMonitorHeatReportImageUpdate() (string, bool) {
	return s.app.TriggerMonitorHeatReportImageUpdate()
}
