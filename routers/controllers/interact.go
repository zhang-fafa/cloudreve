package controllers

import (
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/service/interact"
	"github.com/gin-gonic/gin"
)

// ToggleLike likes or unlikes an item for the current user.
func ToggleLike(c *gin.Context) {
	service := ParametersFromContext[*interact.LikeService](c, interact.LikeParamCtx{})
	resp, err := service.Toggle(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// GetLikeStatus returns whether the current user liked an item.
func GetLikeStatus(c *gin.Context) {
	service := ParametersFromContext[*interact.LikeStatusService](c, interact.LikeStatusParamCtx{})
	resp, err := service.Get(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}

// ListLikes returns a page of a user's liked items.
func ListLikes(c *gin.Context) {
	service := ParametersFromContext[*interact.ListLikeService](c, interact.ListLikeParamCtx{})
	resp, err := service.List(c)
	if err != nil {
		c.JSON(200, serializer.Err(c, err))
		return
	}

	c.JSON(200, serializer.Response{Data: resp})
}
