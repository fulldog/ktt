package response

import "github.com/gin-gonic/gin"

const TraceHeader = "X-Request-ID"

func JSON(c *gin.Context, status, code int, msg string, data any) {
	c.JSON(status, gin.H{
		"code": code, "msg": msg, "data": data,
		"trace_id": c.Writer.Header().Get(TraceHeader),
	})
}
