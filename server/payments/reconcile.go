// 退款补偿：为已取消订单补退款 + 定时对账（覆盖退款前服务中断的中间态）
package payments

import (
	"fmt"

	"github.com/beego/beego/v2/client/orm"
	"github.com/erikwang2013/item-rental/server/models"
)

// RefundOrderPayments 为订单的所有待退款支付单补退款（幂等）：
// 覆盖 1成功（取消流程中断）与 4退款中（退款接口抢占后中断）；
// 逐笔用固定退款单号调用网关退款，成功后标记支付单已退款；
// 失败即返回错误，重试会跳过已标记退款的支付单，只补未完成的。
func RefundOrderPayments(o orm.Ormer, orderID int64, gw Gateway, svc OrderService) error {
	var pays []models.Payment
	if _, err := o.QueryTable(new(models.Payment)).
		Filter("order_id", orderID).
		Filter("status__in", []int{models.PaymentStatusSuccess, models.PaymentStatusRefunding}).
		OrderBy("id").
		All(&pays); err != nil {
		return fmt.Errorf("查询支付单失败: %w", err)
	}
	for i := range pays {
		if err := refundPayment(gw, svc, &pays[i]); err != nil {
			return err
		}
	}
	return nil
}

// refundPayment 退一笔待退款支付（成功/退款中）并标记支付单已退款。
func refundPayment(gw Gateway, svc OrderService, pay *models.Payment) error {
	if _, err := gw.Refund(RefundReq{
		OutTradeNo: pay.OutTradeNo,
		TotalFee:   pay.Amount,
		RefundFee:  pay.Amount,
		RefundNo:   RefundNo(pay.OutTradeNo),
	}); err != nil {
		return fmt.Errorf("退款失败: %w", err)
	}
	if err := svc.MarkPaymentRefunded(pay.OutTradeNo); err != nil {
		return fmt.Errorf("标记退款失败: %w", err)
	}
	return nil
}

// ReconcileRefunds 扫描需要补退款的订单并重试（幂等）：
//   - 支付单 4退款中：退款接口已抢占但网关调用失败/进程中断（订单已被抢占为待支付）
//   - 支付单 1成功且订单 5已取消：取消流程在状态迁移后、退款调用前中断
//
// 多实例并发执行安全：同一支付复用固定 RefundNo（网关幂等），支付单标记为条件更新。
func ReconcileRefunds() error {
	o := orm.NewOrm()
	type orderIDRow struct {
		OrderId int64 `orm:"column(order_id)"`
	}
	var rows []orderIDRow
	if _, err := o.Raw(
		`SELECT DISTINCT p.order_id FROM payments p JOIN orders o ON o.id = p.order_id
		 WHERE p.status = ? OR (p.status = ? AND o.status = ?)
		 ORDER BY p.order_id LIMIT 100`,
		models.PaymentStatusRefunding,
		models.PaymentStatusSuccess, models.OrderStatusCancelled,
	).QueryRows(&rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	gw := DefaultGateway()
	svc := NewOrderService()
	var firstErr error
	for _, r := range rows {
		if err := RefundOrderPayments(o, r.OrderId, gw, svc); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
