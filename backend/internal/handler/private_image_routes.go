package handler

import (
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"os"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// A generation key alone cannot manage routing. Strip the control credential
// before invoking the existing key middleware. Never proxy it to suppliers.
func ImageRouteControlAuth(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	token := os.Getenv("PRIVATE_IMAGE_ROUTE_TOKEN")
	values := c.Request.Header.Values("X-Image-Route-Token")
	c.Request.Header.Del("X-Image-Route-Token")
	if len(token) < 32 || len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(token)) != 1 {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Next()
}

func (h *OpenAIGatewayHandler) ImageRouteControl(c *gin.Context) {
	key, ok := middleware2.GetAPIKeyFromContext(c)
	subject, found := middleware2.GetAuthSubjectFromContext(c)
	if !ok || !found || key == nil || !key.IsActive() || subject.UserID <= 0 || subject.UserID != key.UserID {
		c.Status(http.StatusForbidden)
		return
	}
	query := c.Request.URL.Query()
	if len(query) != 1 || len(query["model"]) != 1 {
		c.Status(http.StatusBadRequest)
		return
	}
	var update *service.ImageRouteUpdate
	if c.Request.Method == http.MethodPut {
		body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10))
		if err != nil || c.ContentType() != "application/json" {
			c.Status(http.StatusBadRequest)
			return
		}
		update, err = service.DecodeImageRouteUpdate(body)
		if err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
	}
	view, err := h.gatewayService.ManageImageRoutes(c.Request.Context(), key, query.Get("model"), update)
	switch {
	case errors.Is(err, service.ErrImageRouteAbsent):
		c.Status(http.StatusNotFound)
	case errors.Is(err, service.ErrImageRouteConflict):
		c.Status(http.StatusConflict)
	case errors.Is(err, service.ErrImageRouteInvalid):
		c.Status(http.StatusUnprocessableEntity)
	case err != nil:
		c.Status(http.StatusServiceUnavailable)
	default:
		c.JSON(http.StatusOK, view)
	}
}
