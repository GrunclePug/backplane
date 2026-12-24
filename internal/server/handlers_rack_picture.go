package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// handleRackPicture downloads a rack as an SVG file.
func (s *Server) handleRackPicture(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	d := views.RackDrawing{
		Face:       normalizeFaceParam(r.URL.Query().Get("face")),
		ShowCables: r.URL.Query().Get("cables") == "1",
	}
	d.Rack, err = s.store.GetRack(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err == nil {
		d.Devices, err = s.store.ListRackDevices(r.Context(), id)
	}
	if err == nil {
		d.PortsByDev, err = s.store.ListRackPorts(r.Context(), id)
	}
	if err == nil {
		d.Cables, err = s.store.ListRackCables(r.Context(), id)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	svg := views.RackSVG(d)
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.svg"`, store.Slugify(d.Rack.Name), d.Face))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(svg)))
	_, _ = w.Write(svg)
}
