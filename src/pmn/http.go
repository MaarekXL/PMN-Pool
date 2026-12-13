package pmn

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strconv"
	"time"
)

// ServePreview simulates a distribution using an operator-supplied amount.
func (l *Ledger) ServePreview(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	anchor, anchorErr := strconv.ParseInt(query.Get("anchor"), 10, 64)
	reward, rewardErr := strconv.ParseUint(query.Get("reward_sompi"), 10, 64)
	workText := query.Get("window_work")
	if anchorErr != nil || anchor <= 0 || rewardErr != nil || len(workText) > 81 {
		http.Error(w, "provide anchor, window_work and reward_sompi as integers", http.StatusBadRequest)
		return
	}
	window, ok := new(big.Int).SetString(workText, 10)
	if !ok || window.Sign() <= 0 {
		http.Error(w, "window_work must be a positive integer", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	preview, err := l.Preview(ctx, anchor, window, reward)
	switch {
	case errors.Is(err, ErrUnknownAnchor):
		http.Error(w, "anchor share not found", http.StatusNotFound)
	case errors.Is(err, ErrPrunedWindow):
		http.Error(w, "PPLNS window reaches purged share history", http.StatusGone)
	case err != nil:
		http.Error(w, "share ledger unavailable", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(preview)
	}
}
