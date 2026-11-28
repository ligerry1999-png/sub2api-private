package middleware

import (
	"net/http"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
)

// RequestBodyLimit 同时限制原始请求体和解码后的请求体。
func RequestBodyLimit(maxBytes int64, budgets ...*pkghttputil.BodyMemoryBudget) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := pkghttputil.WithRequestBodyLimit(c.Request.Context(), maxBytes)
		if len(budgets) > 0 {
			var release func()
			ctx, release = pkghttputil.WithRequestBodyMemoryBudget(ctx, budgets[0])
			defer release()
		}
		c.Request = c.Request.WithContext(ctx)
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		c.Next()
	}
}
