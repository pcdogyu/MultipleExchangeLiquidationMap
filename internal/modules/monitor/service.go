package monitor

import liqmap "multipleexchangeliquidationmap/internal/core"

type Services interface {
	LoadMonitorHeatReportBandPreferences() liqmap.MonitorHeatReportBandPreferences
	SaveMonitorHeatReportBandPreferences(bands []int) error
	TriggerMonitorHeatReportImageUpdate() (string, bool)
}

type service struct {
	core Services
}

func newService() *service {
	return &service{}
}

func newServiceWithCore(core Services) *service {
	return &service{core: core}
}
