package controllers

import (
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	danmakusvc "github.com/cloudreve/Cloudreve/v4/service/danmaku"
	"github.com/gin-gonic/gin"
)

// SendDanmaku creates a danmaku.
func SendDanmaku(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.SendService](c, danmakusvc.SendParamCtx{})
	resp, err := service.Send(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// ListDanmaku lists danmaku in a time window.
func ListDanmaku(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.ListService](c, danmakusvc.ListParamCtx{})
	resp, err := service.List(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// ListMyDanmaku lists danmaku sent by the current user.
func ListMyDanmaku(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.MineService](c, danmakusvc.MineParamCtx{})
	resp, err := service.List(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// DeleteDanmaku deletes a danmaku.
func DeleteDanmaku(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.DeleteService](c, danmakusvc.DeleteParamCtx{})
	if err := service.Delete(c); err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{})
}

// DanmakuWSTicket issues a websocket ticket.
func DanmakuWSTicket(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.WSTicketService](c, danmakusvc.WSTicketParamCtx{})
	resp, err := service.Create(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// DanmakuWS upgrades the connection to a danmaku websocket.
func DanmakuWS(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.WSConnectService](c, danmakusvc.WSConnectParamCtx{})
	service.Connect(c)
}

// DanmakuSSE streams danmaku events with server-sent events.
func DanmakuSSE(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.StreamService](c, danmakusvc.StreamParamCtx{})
	if err := service.Stream(c); err != nil {
		c.JSON(200, serializer.Err(c, err))
	}
}

// ReportInteraction reports a danmaku.
func ReportInteraction(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.ReportService](c, danmakusvc.ReportParamCtx{})
	resp, err := service.Report(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// AdminListDanmakuReports lists danmaku reports.
func AdminListDanmakuReports(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.AdminListReportsService](c, danmakusvc.AdminReportsParamCtx{})
	resp, err := service.List(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// AdminHideDanmaku hides or restores a danmaku.
func AdminHideDanmaku(c *gin.Context) {
	service := ParametersFromContext[*danmakusvc.AdminHideService](c, danmakusvc.AdminHideParamCtx{})
	resp, err := service.Hide(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}
