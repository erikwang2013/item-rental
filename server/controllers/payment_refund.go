// 支付退款：退款守卫 + 状态抢占（1待取->0待支付 + 支付单->退款中）+ 调用网关
package controllers

import (
	"strconv"

	"github.com/beego/beego/v2/client/orm"
	"github.com/erikwang2013/item-rental/server/middleware"
	"github.com/erikwang2013/item-rental/server/models"
	"github.com/erikwang2013/item-rental/server/payments"
)

// refundRequest 退款请求
// OrderId 为 snowflake 字符串形态(snowflake id > 2^53,JS 数字不安全,契约与 item_id 一致)
type refundRequest struct {
	OrderId      string `json:"order_id"`      // 订单ID(snowflake 字符串)
	RefundReason string `json:"refund_reason"` // 退款原因（可选）
}

// Refund 发起退款（需登录，仅订单租客或房东可操作）。
// POST /api/v1/pay/refund
// 请求：{"order_id":1,"refund_reason":"拍错了"}
// 流程：事务内锁订单并抢占（1待取->0待支付 + 支付单->退款中）→ 调微信退款（mock 直接成功）
// → 支付单 退款中->已退款（订单保持待支付）。
// 网关失败/中断时停在「订单待支付 + 支付单退款中」，重试或后台对账可补退。
func (c *PaymentController) Refund() {
	uid, ok := middleware.GetUserID(c.Ctx)
	if !ok {
		c.Fail(401, "未登录")
		return
	}

	var req refundRequest
	if err := c.Ctx.BindJSON(&req); err != nil {
		c.Fail(400, "参数错误")
		return
	}
	orderId, err := strconv.ParseInt(req.OrderId, 10, 64)
	if err != nil || orderId <= 0 {
		c.Fail(400, "参数错误")
		return
	}

	pay, code, msg := claimRefund(orderId, uid)
	if code != 0 {
		c.Fail(code, msg)
		return
	}

	// 调用微信退款（mock 模式直接成功）；退款单号按支付单固定，重试时微信幂等
	refundNo := payments.RefundNo(pay.OutTradeNo)
	gw := payments.DefaultGateway()
	res, err := gw.Refund(payments.RefundReq{
		OutTradeNo: pay.OutTradeNo,
		TotalFee:   pay.Amount,
		RefundFee:  pay.Amount,
		RefundNo:   refundNo,
	})
	if err != nil {
		// 不回滚抢占：网关错误下退款结果不确定（可能已退款但响应丢失），
		// 回滚会让订单重新可 pickup，形成"已退款但可租赁"的状态。
		// 支付单留在「退款中」：可直接重试本接口（RefundNo 固定、微信幂等），
		// 或由后台对账补退款。
		c.Fail(500, "退款失败，请重试: "+err.Error())
		return
	}

	// 退款成功：只标记支付单 退款中/成功 -> 已退款，绝不重置订单——订单已抢占为
	// 待支付，用 MarkRefunded 会把并发重新支付后的订单错误重置回 0。
	if err := payments.NewOrderService().MarkPaymentRefunded(pay.OutTradeNo); err != nil {
		c.Fail(500, "退款处理失败: "+err.Error())
		return
	}

	c.OK(map[string]any{
		"refund_id": res.RefundID,
		"refund_no": refundNo,
		"mock":      res.Mock,
	})
}

// claimRefund 事务内锁订单并抢占退款：校验归属/状态/支付流水，
// 把 1待取->0待支付 且成功支付单->退款中；重试时支付单已是退款中直接放行。
// 成功返回支付单；失败返回非 0 对外 code/msg。
func claimRefund(orderId, uid int64) (*models.Payment, int, string) {
	tx, err := orm.NewOrm().Begin()
	if err != nil {
		return nil, 500, "退款处理失败"
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	order := models.Order{Id: orderId}
	if err := tx.ReadForUpdate(&order); err != nil {
		if err == orm.ErrNoRows {
			return nil, 404, "订单不存在"
		}
		return nil, 500, "退款处理失败"
	}
	if order.RenterId != uid && order.OwnerId != uid {
		return nil, 403, "无权操作该订单"
	}

	// 当前支付流水：成功或退款中的支付单（换渠道后旧单可能被置 Failed 但用户
	// 实际已付款，故按状态筛选）；订单已绑定流水时按交易号过滤，确保退的是当前这笔。
	payQuery := tx.QueryTable(new(models.Payment)).
		Filter("order_id", order.Id).
		Filter("status__in", []int{models.PaymentStatusSuccess, models.PaymentStatusRefunding})
	if order.PayTradeNo != "" {
		payQuery = payQuery.Filter("transaction_id", order.PayTradeNo)
	}
	var pay models.Payment
	payErr := payQuery.OrderBy("-id").One(&pay)

	switch order.Status {
	case models.OrderStatusToPickup:
		if payErr != nil {
			return nil, 404, "支付单不存在"
		}
		if pay.Status != models.PaymentStatusSuccess {
			return nil, 409, "支付单状态不允许退款"
		}
		// 抢占 1->0：与取货 1->2 互斥；回填历史支付流水，退款期间同 tx 的
		// 迟到回调才能判定为 Done，不会把订单重新标回已支付。
		update := map[string]any{"status": models.OrderStatusPending}
		if order.PayTradeNo == "" {
			update["pay_trade_no"] = pay.TransactionId
		}
		n, err := tx.QueryTable(new(models.Order)).
			Filter("id", order.Id).
			Filter("status", models.OrderStatusToPickup).
			Update(update)
		if err != nil {
			return nil, 500, "更新订单状态失败"
		}
		if n == 0 {
			return nil, 409, "订单状态已变化"
		}
		// 支付单同事务置为退款中：中断后对账可识别并补退
		n, err = tx.QueryTable(new(models.Payment)).
			Filter("id", pay.Id).
			Filter("status", models.PaymentStatusSuccess).
			Update(map[string]any{"status": models.PaymentStatusRefunding})
		if err != nil {
			return nil, 500, "更新支付单状态失败"
		}
		if n == 0 {
			return nil, 409, "支付单状态已变化"
		}
		pay.Status = models.PaymentStatusRefunding
	case models.OrderStatusPending:
		if payErr != nil {
			return nil, 404, "支付单不存在"
		}
		// 必须确认退的就是订单当前支付流水，否则回调与退款并发会产生"待取+已退款"。
		if order.PayTradeNo == "" || order.PayTradeNo != pay.TransactionId {
			return nil, 409, "订单支付流水未绑定，请稍后重试或改用取消"
		}
		if pay.Status == models.PaymentStatusSuccess {
			// 旧版本中断残留（订单已抢占但支付单仍为成功）：转退款中后继续补退
			n, err := tx.QueryTable(new(models.Payment)).
				Filter("id", pay.Id).
				Filter("status", models.PaymentStatusSuccess).
				Update(map[string]any{"status": models.PaymentStatusRefunding})
			if err != nil {
				return nil, 500, "更新支付单状态失败"
			}
			if n == 0 {
				return nil, 409, "支付单状态已变化"
			}
			pay.Status = models.PaymentStatusRefunding
		}
	default:
		return nil, 409, "当前订单状态不允许退款"
	}

	if err := tx.Commit(); err != nil {
		return nil, 500, "退款处理失败"
	}
	committed = true
	return &pay, 0, ""
}
