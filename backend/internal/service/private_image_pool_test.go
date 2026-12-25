package service

import (
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPrivateImageCircuit(t *testing.T) {
	h := imageCircuits{state: make(map[imagePoolKey]imageCircuit)}
	k := imagePoolKey{156, "model"}
	now := time.Now()
	h.result(k, now, false)
	h.result(k, now.Add(time.Second), true)
	require.False(t, h.allow(k, now.Add(time.Minute)))
	require.True(t, h.allow(imagePoolKey{154, "model"}, now))
	later := now.Add(3 * time.Minute)
	require.True(t, h.allow(k, later))
	require.False(t, h.allow(k, later))
	h.result(k, later, true)
	require.True(t, h.allow(k, later))
	require.True(t, h.allow(k, later))
	require.False(t, HasOrderedImages(WithOrderedImages(t.Context(), &Group{}, "model")))
}
func TestPrivateImageTimeout(t *testing.T) {
	r, stop, cancel := imageHeaderBudget(httptest.NewRequest("POST", "/", nil), time.Millisecond)
	defer cancel()
	select {
	case <-r.Context().Done():
		require.False(t, stop())
	case <-time.After(time.Second):
		t.Fatal("no timeout")
	}
}
