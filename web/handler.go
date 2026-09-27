package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	v1 "ai-operator/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type SuggestionPage struct {
	Items    []v1.FixSuggestion `json:"items"`
	Continue string             `json:"continue,omitempty"`
}

func ListSuggestionsHandler(reader client.Reader, namespace string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if namespace == "" {
			http.Error(w, "namespace is not configured", http.StatusServiceUnavailable)
			return
		}
		if requested := r.URL.Query().Get("namespace"); requested != "" && requested != namespace {
			http.Error(w, "namespace is outside this operator's scope", http.StatusForbidden)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		list := &v1.FixSuggestionList{}
		if err := reader.List(ctx, list, client.InNamespace(namespace), client.Limit(100), client.Continue(r.URL.Query().Get("continue"))); err != nil {
			switch {
			case apierrors.IsResourceExpired(err), apierrors.IsGone(err):
				http.Error(w, "continuation token expired; restart listing", http.StatusGone)
			case apierrors.IsBadRequest(err):
				http.Error(w, "invalid continuation token", http.StatusBadRequest)
			default:
				http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		if list.Items == nil {
			list.Items = []v1.FixSuggestion{}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(SuggestionPage{Items: list.Items, Continue: list.Continue})
	}
}
