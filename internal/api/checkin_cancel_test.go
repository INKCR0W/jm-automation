package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestPerformCheckInCancelsRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// A missing user ID causes a login-state error without sending an API request.
		checkIn := &CheckInAPI{location: time.UTC}
		result := make(chan error, 1)
		go func() {
			result <- checkIn.PerformCheckIn(ctx)
		}()
		synctest.Wait()

		start := time.Now()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("PerformCheckIn returned %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("canceled retry waited %v", elapsed)
		}
	})
}

func TestCanceledFallbackReturnsTheOriginalError(t *testing.T) {
	var requests requestRecorder
	domain := requests.start(t, "domain", func(w http.ResponseWriter, _ *http.Request) {
		writeRoutingResponse(t, w, `{"code":200,"data":null}`)
	})
	synctest.Test(t, func(t *testing.T) {
		// 当年的三次请求在 15 秒内结束，超时落在查上一年的退避里
		ctx, cancel := context.WithTimeout(t.Context(), 17*time.Second)
		defer cancel()
		err := NewCheckInAPI(newRoutingTestClient(t, domain), "test-user", time.UTC).PerformCheckIn(ctx)
		if err != context.DeadlineExceeded {
			t.Errorf("error = %v, want context.DeadlineExceeded unchanged", err)
		}
	})
	requests.assert(t, slices.Repeat([]string{"domain " + PathDailyList}, 4)...)
}
