// 支付控制器：创建支付单 + 接收微信回调
package controllers

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/beego/beego/v2/client/orm"
	"github.com/erikwang2013/item-rental/server/middleware"
	"github.com/erikwang2013/item-rental/server/models"
	"github.com/erikwang2013/item-rental/server/payments"
	"github.com/erikwang2013/item-rental/server/services"
)

// PaymentController 支付相关接口
type PaymentController struct {
	BaseController
}

// unifiedOrderRequest 创建支付单请求
type unifiedOrderRequest struct {
	OrderNo string `json:"order_no"` // 订单号
	Channel string `json:"channel"`  // native / jsapi
	OpenID  string `json:"openid"`   // JSAPI 支付必传
}

// UnifiedOrder 创建支付单并调用微信统一下单。
// POST /api/v1/pay/unifiedorder（需登录）
// 请求：{"order_no":"ORD...","channel":"native","openid":""}
func (c *PaymentController) UnifiedOrder() {
	uid, ok := middleware.GetUserID(c.Ctx)
	if !ok {
		c.Fail(401, "未登录")
		return
	}

	var req unifiedOrderRequest
	if err := c.Ctx.BindJSON(&req); err != nil || req.OrderNo == "" {
		c.Fail(400, "参数错误")
		return
	}
	if req.Channel == "" {
		req.Channel = payments.ChannelNative
	}
	if req.Channel != payments.ChannelNative && req.Channel != payments.ChannelJSAPI {
		c.Fail(400, "不支持的支付渠道")
		return
	}

	// 阶段一：事务 + 订单行锁串行化同一订单的支付单创建，防止并发请求
	// 各自建出 pending 支付单（跨实例同样生效，锁在共享 MySQL 上）。
	tx, err := orm.NewOrm().Begin()
	if err != nil {
		c.Fail(500, "创建支付单失败")
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	order := &models.Order{}
	if err := tx.QueryTable(new(models.Order)).
		Filter("order_no", req.OrderNo).ForUpdate().One(order); err != nil {
		if err == orm.ErrNoRows {
			c.Fail(404, "订单不存在")
		} else {
			c.Fail(500, "查询订单失败")
		}
		return
	}
	if order.RenterId != uid {
		c.Fail(403, "无权为该订单支付")
		return
	}
	if order.Status != models.OrderStatusPending {
		c.Fail(400, "订单状态不允许支付")
		return
	}

	// 退款抢占后订单为待支付但已有一笔成功支付（或退款中）：禁止再发起支付，
	// 否则用户二次扣款，后续退款只会处理最新一笔，旧成功单被遗留。
	if n, err := tx.QueryTable(new(models.Payment)).
		Filter("order_id", order.Id).
		Filter("status__in", []int{models.PaymentStatusSuccess, models.PaymentStatusRefunding}).
		Count(); err != nil {
		c.Fail(500, "查询支付单失败")
		return
	} else if n > 0 {
		c.Fail(409, "订单已有成功支付或退款处理中，请重试退款或取消")
		return
	}

	// 幂等：复用 2 小时内同渠道的待支付单，避免重复下单；
	// 过期或换渠道时旧单置为失败并新建（微信预支付单已失效，复用同一 out_trade_no 无法支付）。
	var existing models.Payment
	var payID int64
	var outTradeNo string
	err = tx.QueryTable(new(models.Payment)).
		Filter("order_id", order.Id).
		Filter("status", models.PaymentStatusPending).
		OrderBy("-id").
		One(&existing)
	if err == nil {
		if canReusePending(existing.Channel, existing.CreatedAt, time.Now(), req.Channel) {
			payID, outTradeNo = existing.Id, existing.OutTradeNo
		} else {
			// 过期/换渠道：旧待支付单置为失败，随后新建
			if _, err := tx.QueryTable(new(models.Payment)).
				Filter("id", existing.Id).
				Filter("status", models.PaymentStatusPending).
				Update(map[string]any{"status": models.PaymentStatusFailed}); err != nil {
				c.Fail(500, "更新支付单失败")
				return
			}
		}
	} else if err != orm.ErrNoRows {
		// 真实查询错误不能当成"无待支付单"，否则会多建一张 pending 支付单
		c.Fail(500, "查询支付单失败")
		return
	}
	if outTradeNo == "" {
		// 新建支付单
		outTradeNo = genTradeNo(order.Id)
		pay := &models.Payment{
			Id:         services.NextID(),
			OrderId:    order.Id,
			OutTradeNo: outTradeNo,
			Channel:    req.Channel,
			Amount:     order.RentAmount,
			Status:     models.PaymentStatusPending,
		}
		if _, err := tx.Insert(pay); err != nil {
			c.Fail(500, "创建支付单失败")
			return
		}
		payID = pay.Id
	}
	if err := tx.Commit(); err != nil {
		c.Fail(500, "创建支付单失败")
		return
	}
	committed = true

	// 阶段二：调网关。网络调用放在事务外，避免持行锁等待外部 IO。
	clientIP := c.Ctx.Input.IP()
	gw := payments.DefaultGateway()
	res, err := gw.CreatePrepay(payments.UnifiedOrderReq{
		OutTradeNo: outTradeNo,
		Body:       "租赁订单 " + req.OrderNo,
		Amount:     order.RentAmount,
		Channel:    req.Channel,
		OpenID:     req.OpenID,
		ClientIP:   clientIP,
	})
	if err != nil {
		c.Fail(500, "统一下单失败: "+err.Error())
		return
	}

	// 阶段三（mock）：支付成功与订单 0->1 在同一事务内提交，
	// 中断时整体回滚，不会留下"支付成功但订单待支付"的中间态。
	if res.Mock {
		if code, msg := completeMockPayment(order.Id, payID, "MOCK-"+outTradeNo); code != 0 {
			c.Fail(code, msg)
			return
		}
	}

	c.OK(map[string]any{
		"out_trade_no": outTradeNo,
		"amount":       order.RentAmount,
		"prepay":       res,
	})
}

// completeMockPayment 完成 mock 支付：单事务内锁订单行，把支付单 0->1
// 且订单 0->1（绑定支付流水）一起提交。返回 0 表示成功，否则为对外 code/msg。
// 订单已被并发取消/支付时作废本次待支付单（mock 未真实扣款），返回 409。
func completeMockPayment(orderID, payID int64, txID string) (int, string) {
	tx, err := orm.NewOrm().Begin()
	if err != nil {
		return 500, "mock 支付失败"
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	order := models.Order{Id: orderID}
	if err := tx.ReadForUpdate(&order); err != nil {
		return 500, "mock 支付失败"
	}
	pay := models.Payment{Id: payID}
	if err := tx.Read(&pay); err != nil {
		return 500, "mock 支付失败"
	}
	if pay.Status == models.PaymentStatusSuccess {
		// 并发请求复用了同一支付单：订单已绑定本笔流水则幂等成功
		if order.Status == models.OrderStatusToPickup && order.PayTradeNo == txID {
			return 0, ""
		}
		return 409, "订单状态已变化"
	}
	if pay.Status != models.PaymentStatusPending {
		return 409, "支付单状态不允许支付"
	}
	if order.Status != models.OrderStatusPending {
		// 订单已取消/已支付：作废待支付单，避免支付成功挂在非待支付订单上
		if _, err := tx.QueryTable(new(models.Payment)).
			Filter("id", payID).
			Filter("status", models.PaymentStatusPending).
			Update(map[string]any{"status": models.PaymentStatusFailed}); err != nil {
			return 500, "mock 支付失败"
		}
		if err := tx.Commit(); err != nil {
			return 500, "mock 支付失败"
		}
		committed = true
		return 409, "订单状态已变化，请重新下单"
	}
	if _, err := tx.QueryTable(new(models.Payment)).
		Filter("id", payID).
		Filter("status", models.PaymentStatusPending).
		Update(map[string]any{
			"status":         models.PaymentStatusSuccess,
			"transaction_id": txID,
		}); err != nil {
		return 500, "mock 支付失败"
	}
	n, err := tx.QueryTable(new(models.Order)).
		Filter("id", orderID).
		Filter("status", models.OrderStatusPending).
		Update(map[string]any{
			"status":       models.OrderStatusToPickup,
			"pay_trade_no": txID,
		})
	if err != nil || n == 0 {
		return 500, "mock 支付失败"
	}
	if err := tx.Commit(); err != nil {
		return 500, "mock 支付失败"
	}
	committed = true
	return 0, ""
}

// Notify 接收微信支付回调（公开，内部做验签）。
// POST /api/v1/pay/notify
// 微信要求成功返回 <xml><return_code><![CDATA[SUCCESS]]></return_code></xml>，
// 失败返回 FAIL 以便微信重试。
func (c *PaymentController) Notify() {
	raw, err := io.ReadAll(c.Ctx.Request.Body)
	if err != nil {
		c.writeNotifyResult(false)
		return
	}

	gw := payments.DefaultGateway()
	if err := gw.HandleNotify(raw); err != nil {
		// 处理失败：返回 FAIL，微信稍后重试
		c.writeNotifyResult(false)
		return
	}
	// 处理成功：返回 SUCCESS，微信不再重发
	c.writeNotifyResult(true)
}

// writeNotifyResult 输出微信要求的 XML 应答。
func (c *PaymentController) writeNotifyResult(success bool) {
	code := "FAIL"
	if success {
		code = "SUCCESS"
	}
	c.Ctx.Output.Header("Content-Type", "text/xml; charset=utf-8")
	_ = c.Ctx.Output.Body([]byte("<xml><return_code><![CDATA[" + code + "]]></return_code></xml>"))
}

// genTradeNo 生成商户订单号：RENT + 时间戳毫秒 + 订单ID，保证唯一。
func genTradeNo(orderID int64) string {
	return fmt.Sprintf("RENT%d%s", time.Now().UnixMilli(), strconv.FormatInt(orderID, 10))
}

// canReusePending 判断待支付单能否复用：渠道一致且创建未满 2 小时。
// 微信预支付单有效期约 2 小时，过期或换渠道后必须换新 out_trade_no，否则用户无法支付。
func canReusePending(channel string, createdAt, now time.Time, reqChannel string) bool {
	return channel == reqChannel && now.Sub(createdAt) < 2*time.Hour
}
