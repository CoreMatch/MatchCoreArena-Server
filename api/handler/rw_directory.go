package handler

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"MatchCoreArena-Server/internal/metrics"
	"MatchCoreArena-Server/internal/response"
	"MatchCoreArena-Server/internal/service"
)

func RWLobbies(directory *service.RWDirectory) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if directory != nil {
			snapshot, err := directory.Snapshot(time.Now().UTC())
			if err == nil {
				outcome := "available"
				if len(snapshot.Lobbies) == 0 {
					outcome = "empty"
				}
				metrics.Default.Inc(metrics.RWDirectoryReadPrefix+outcome, 1)
				response.OK(c, "", snapshot)
				return
			}
			metrics.Default.Inc(metrics.RWDirectoryReadPrefix+"unavailable", 1)
		}
		id, _ := c.Get("request_id")
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false, "message": "RW lobby directory unavailable", "code": "rw_dependency_unavailable",
			"meta": gin.H{"request_id": id},
		})
	}
}
