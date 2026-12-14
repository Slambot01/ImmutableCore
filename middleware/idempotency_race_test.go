package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// countingRouter wires the middleware in front of a slow handler that counts executions.
func countingRouter(db *gorm.DB, calls *atomic.Int32, status int) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", c.GetHeader("X-Test-User"))
		c.Next()
	})
	r.Use(IdempotencyMiddleware(db))
	r.POST("/pay", func(c *gin.Context) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond) // widen the race window
		c.JSON(status, gin.H{"ok": status < 500})
	})
	return r
}

func doPay(r *gin.Engine, user, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/pay", bytes.NewBufferString(`{"amount":10}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Test-User", user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestIdempotency_ConcurrentSameKeyRunsHandlerOnce(t *testing.T) {
	db := setupIdempotencyTestDB(t)
	var calls atomic.Int32
	r := countingRouter(db, &calls, http.StatusCreated)
	user, key := uuid.NewString(), uuid.NewString()

	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = doPay(r, user, key).Code
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int32(1), calls.Load(), "handler must run exactly once")
	for _, c := range codes {
		assert.Contains(t, []int{http.StatusCreated, http.StatusConflict}, c)
	}
}

func TestIdempotency_KeyIsScopedPerUser(t *testing.T) {
	db := setupIdempotencyTestDB(t)
	var calls atomic.Int32
	r := countingRouter(db, &calls, http.StatusCreated)
	key := uuid.NewString()

	assert.Equal(t, http.StatusCreated, doPay(r, uuid.NewString(), key).Code)
	assert.Equal(t, http.StatusCreated, doPay(r, uuid.NewString(), key).Code)
	assert.Equal(t, int32(2), calls.Load(), "another user's key must not replay this user's response")
}

func TestIdempotency_ServerErrorsAreNotCached(t *testing.T) {
	db := setupIdempotencyTestDB(t)
	var calls atomic.Int32
	r := countingRouter(db, &calls, http.StatusInternalServerError)
	user, key := uuid.NewString(), uuid.NewString()

	doPay(r, user, key)
	doPay(r, user, key)
	assert.Equal(t, int32(2), calls.Load(), "a 5xx must be retryable with the same key")
}
