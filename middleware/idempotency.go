package middleware

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"time"

	"finance-dashboard/models"
	"finance-dashboard/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// IdempotencyMiddleware prevents duplicate processing of mutating requests.
// Clients include an Idempotency-Key header. The key is scoped to the caller,
// the method and the route, and is claimed atomically BEFORE the handler runs,
// so concurrent retries cannot both execute:
//   - first request with the key: runs, and its response is stored
//   - same key + same body after completion: stored response is replayed
//   - same key while the first is still running: 409 Conflict
//   - same key + different body: 422 Unprocessable Entity
//
// 5xx responses are not stored, so the client can retry them. Keys expire after 24 hours.
func IdempotencyMiddleware(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Only apply to mutating methods.
		if c.Request.Method != http.MethodPost && c.Request.Method != http.MethodPut && c.Request.Method != http.MethodDelete {
			c.Next()
			return
		}

		key := c.GetHeader("Idempotency-Key")
		if key == "" {
			// No idempotency key provided: proceed normally.
			c.Next()
			return
		}

		userID := c.GetString("userID")

		// Read and hash the request body for mismatch detection.
		bodyBytes, err := io.ReadAll(c.Request.Body)
		if err != nil {
			utils.Error(c, http.StatusBadRequest, "failed to read request body")
			c.Abort()
			return
		}
		// Restore the body so downstream handlers can read it.
		c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
		requestHash := hashBody(bodyBytes)

		// Hashing keeps the stored key within varchar(255) whatever the client sends.
		scopedKey := hashBody([]byte(userID + "\n" + c.Request.Method + "\n" + c.FullPath() + "\n" + key))

		// Free the key if a previous use has expired but not been cleaned up yet.
		db.Where(`"key" = ? AND expires_at <= ?`, scopedKey, time.Now()).Delete(&models.IdempotencyKey{})

		// Claim the key: only the request whose INSERT succeeds runs the handler.
		// ResponseCode 0 marks "still processing".
		record := models.IdempotencyKey{Key: scopedKey, RequestHash: requestHash}
		if uid, parseErr := uuid.Parse(userID); parseErr == nil {
			record.UserID = uid
		}
		res := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&record)
		if res.Error != nil {
			// Fail closed: without the store we cannot promise exactly-once.
			utils.Error(c, http.StatusServiceUnavailable, "idempotency store unavailable, please retry")
			c.Abort()
			return
		}

		if res.RowsAffected == 0 {
			var existing models.IdempotencyKey
			if err := db.Where(`"key" = ?`, scopedKey).First(&existing).Error; err != nil {
				utils.Error(c, http.StatusServiceUnavailable, "idempotency store unavailable, please retry")
				c.Abort()
				return
			}
			switch {
			case existing.RequestHash != requestHash:
				utils.Error(c, http.StatusUnprocessableEntity, "idempotency key already used with a different request body")
			case existing.ResponseCode == 0:
				utils.Error(c, http.StatusConflict, "a request with this idempotency key is still being processed")
			default:
				c.Data(existing.ResponseCode, "application/json; charset=utf-8", []byte(existing.ResponseBody))
			}
			c.Abort()
			return
		}

		// A panic must not leave the key stuck in "processing" for 24 hours.
		defer func() {
			if r := recover(); r != nil {
				db.Delete(&record)
				panic(r)
			}
		}()

		writer := &responseCapture{
			ResponseWriter: c.Writer,
			body:           &bytes.Buffer{},
			statusCode:     http.StatusOK, // default matches Go's implicit 200
		}
		c.Writer = writer

		c.Next()

		if writer.statusCode >= http.StatusInternalServerError {
			db.Delete(&record)
			return
		}
		db.Model(&record).Updates(map[string]interface{}{
			"response_code": writer.statusCode,
			"response_body": writer.body.String(),
		})
	}
}

// responseCapture wraps gin.ResponseWriter to capture the response body and status.
type responseCapture struct {
	gin.ResponseWriter
	body       *bytes.Buffer
	statusCode int
}

func (w *responseCapture) Write(b []byte) (int, error) {
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

func (w *responseCapture) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func hashBody(body []byte) string {
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:])
}
