package monitor

import (
	"net/http"
)

func Mount(mux *http.ServeMux, core Services) {
	svc := newServiceWithCore(core)
	mux.HandleFunc("/monitor", svc.handlePage)
	mux.HandleFunc("/api/monitor/heat-report-bands", svc.handleHeatReportBands)
}
