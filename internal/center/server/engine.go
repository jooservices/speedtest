package server

import (
	"net/http"

	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

func parseEngine(w http.ResponseWriter, r *http.Request) (string, bool) {
	values, present := r.URL.Query()["engine"]
	if !present {
		return "", true
	}
	if len(values) != 1 || !enginecap.Fleet(values[0]) {
		return "", invalid(w, r, "engine must be ookla or librespeed.")
	}
	return values[0], true
}
