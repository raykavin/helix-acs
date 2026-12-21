package handler

import (
	"net/http"

	"github.com/gorilla/mux"
)

// RequestSummon schedules a full parameter refresh at the next Inform.
func (h *TaskHandler) RequestSummon(w http.ResponseWriter, r *http.Request) {
	serial := mux.Vars(r)["serial"]
	if h.requireDevice(w, r, serial) == nil {
		return
	}
	if err := h.taskQueue.RequestSummon(r.Context(), serial); err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to schedule refresh")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "scheduled"})
}
