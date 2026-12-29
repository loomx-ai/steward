package httptransport

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

func (api *API) observeUsage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		writer := middleware.NewWrapResponseWriter(response, request.ProtoMajor)
		next.ServeHTTP(writer, request)
		api.dependencies.Usage.Observe(request.Method+" "+chi.RouteContext(request.Context()).RoutePattern(), writer.Status())
	})
}

func (api *API) statistics(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	client := api.dependencies.Usage
	if request.Method == http.MethodPut {
		var input struct {
			Enabled  *bool `json:"enabled"`
			Features *bool `json:"features"`
		}
		request.Body = http.MaxBytesReader(response, request.Body, 1024)
		if decodeJSON(request, &input) != nil || input.Enabled == nil || input.Features == nil || *input.Features && !*input.Enabled {
			writeError(response, http.StatusBadRequest, errors.New("invalid statistics preference"))
			return
		}
		if client.Configure(*input.Enabled, *input.Features) != nil {
			writeError(response, http.StatusServiceUnavailable, errors.New("statistics unavailable"))
			return
		}
	}
	settings, err := client.Settings()
	if err != nil {
		writeError(response, http.StatusServiceUnavailable, errors.New("statistics unavailable"))
		return
	}
	writeJSON(response, http.StatusOK, settings)
}
