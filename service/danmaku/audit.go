package danmaku

import (
	"context"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
)

// writeModerationLog records an audit entry for a danmaku governance action.
// Failures are logged and never block the user operation.
func writeModerationLog(ctx context.Context, dep dependency.Dep, itemID int64, scene, action, rule string, operatorID int, detail string) {
	_, err := dep.DBClient().ModerationLog.Create().
		SetBizType(ReportBizDanmaku).
		SetItemID(itemID).
		SetScene(scene).
		SetAction(action).
		SetRule(rule).
		SetOperatorID(operatorID).
		SetDetail(detail).
		Save(ctx)
	if err != nil {
		dep.Logger().Warning("Failed to write moderation log for danmaku %d: %s", itemID, err)
	}
}
