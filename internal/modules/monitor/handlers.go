package monitor

import (
	"encoding/json"
	"net/http"

	"multipleexchangeliquidationmap/internal/platform/httpx"
	"multipleexchangeliquidationmap/internal/platform/pageview"
	"multipleexchangeliquidationmap/internal/shared/pages"
)

func (s *service) handlePage(w http.ResponseWriter, r *http.Request) {
	pageview.Serve(w, r, pages.Monitor(), nil, pageview.Options{
		DefaultQuery: map[string]string{"days": "30"},
		NoStore:      true,
	})
}

func (s *service) handleHeatReportBands(w http.ResponseWriter, r *http.Request) {
	httpx.NoStore(w)
	switch r.Method {
	case http.MethodGet:
		httpx.WriteJSON(w, http.StatusOK, s.core.LoadMonitorHeatReportBandPreferences())
	case http.MethodPost:
		defer r.Body.Close()
		var req struct {
			Bands []int `json:"bands"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
			http.Error(w, "invalid band list", http.StatusBadRequest)
			return
		}
		if len(req.Bands) > 64 {
			http.Error(w, "too many bands", http.StatusBadRequest)
			return
		}
		for _, band := range req.Bands {
			if band <= 0 || band > 10000 {
				http.Error(w, "invalid band", http.StatusBadRequest)
				return
			}
		}
		if err := s.core.SaveMonitorHeatReportBandPreferences(req.Bands); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		message, started := s.core.TriggerMonitorHeatReportImageUpdate()
		preferences := s.core.LoadMonitorHeatReportBandPreferences()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"bands":            preferences.Bands,
			"configured":       preferences.Configured,
			"telegram_started": started,
			"telegram_message": message,
		})
	default:
		httpx.MethodNotAllowed(w)
	}
}
