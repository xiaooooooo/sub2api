package admin

import (
	"errors"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *SettingHandler) GetGatewayTuning(c *gin.Context) {
	response.Success(c, h.settingService.GatewayTuning())
}

func (h *SettingHandler) UpdateGatewayTuning(c *gin.Context) {
	// Older admin clients omit prompt_cache when saving unrelated settings.
	current := h.settingService.GatewayTuning()
	req := service.GatewayTuningSettings{Values: &config.GatewayTuning{PromptCache: current.Values.PromptCache}}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2<<20)
	if err := c.ShouldBindJSON(&req); err != nil || req.Values == nil {
		response.BadRequest(c, "Invalid gateway settings")
		return
	}
	if err := req.Values.Validate(); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	err := h.settingService.SaveGatewayTuning(c.Request.Context(), req.Version, *req.Values)
	if errors.Is(err, service.ErrTuningChanged) {
		response.Error(c, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, h.settingService.GatewayTuning())
}
