package handler

import (
	"context"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"MatchCoreArena-Server/api/middleware"
	"MatchCoreArena-Server/internal/apperr"
	"MatchCoreArena-Server/internal/response"
	"MatchCoreArena-Server/internal/service"
)

type bedWarsRooms interface {
	RejoinRoom(context.Context, int64, int64, string) (*service.ActiveRoomAssignment, error)
	Rooms(context.Context, string) ([]service.RoomLifecycle, error)
	RoomEvent(context.Context, string, service.RoomEvent) (*service.RoomLifecycle, error)
}

type BedWarsHandler struct {
	rooms bedWarsRooms
}

func NewBedWarsHandler(rooms bedWarsRooms) *BedWarsHandler {
	return &BedWarsHandler{rooms: rooms}
}

func (h *BedWarsHandler) Rejoin(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("groupId"), 10, 64)
	if err != nil || id < 1 {
		response.FailCode(c, apperr.CodeMCAInvalidRequest, "invalid BedWars group ID")
		return
	}
	assignment, err := h.rooms.RejoinRoom(c.Request.Context(), middleware.GetUID(c), id, middleware.GetAccessToken(c))
	if err != nil {
		response.Fail(c, "could not verify the BedWars assignment", err)
		return
	}
	response.OK(c, "active BedWars assignment", assignment)
}

func (h *BedWarsHandler) Rooms(c *gin.Context) {
	if !canManageBedWarsRooms(c) {
		response.FailCode(c, apperr.CodeOAuthInsufficientScope, "room inventory requires OPS credentials for this game server")
		return
	}
	rooms, err := h.rooms.Rooms(c.Request.Context(), c.Param("server"))
	if err != nil {
		response.Fail(c, "could not get BedWars room inventory", err)
		return
	}
	response.OK(c, "BedWars room inventory", rooms)
}

func (h *BedWarsHandler) Event(c *gin.Context) {
	if !canManageBedWarsRooms(c) {
		response.FailCode(c, apperr.CodeOAuthInsufficientScope, "room events require OPS credentials for this game server")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	var event service.RoomEvent
	if err := c.ShouldBindJSON(&event); err != nil {
		response.FailCode(c, apperr.CodeMCAInvalidRequest, "invalid BedWars room event")
		return
	}
	room, err := h.rooms.RoomEvent(c.Request.Context(), c.Param("server"), event)
	if err != nil {
		response.Fail(c, "could not apply the BedWars room event", err)
		return
	}
	response.OK(c, "BedWars room state", room)
}

func canManageBedWarsRooms(c *gin.Context) bool {
	return middleware.GetOps(c) && middleware.HasScope(c, "bedwars:room:"+c.Param("server"))
}
