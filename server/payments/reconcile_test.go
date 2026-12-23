// 退款补偿单元测试：单笔成功支付补退款（成功/网关失败分支），无 DB 依赖
package payments

import (
	"errors"
	"testing"

	"github.com/erikwang2013/item-rental/server/models"
)

// stubGateway 记录退款请求的网关桩，可注入退款错误。
type stubGateway struct {
	refundReqs []RefundReq
	refundErr  error
}

func (s *stubGateway) CreatePrepay(UnifiedOrderReq) (*PrepayResult, error) {
	return &PrepayResult{Mock: true}, nil
}

func (s *stubGateway) HandleNotify([]byte) error { return nil }

func (s *stubGateway) Refund(req RefundReq) (*RefundResult, error) {
	s.refundReqs = append(s.refundReqs, req)
	if s.refundErr != nil {
		return nil, s.refundErr
	}
	return &RefundResult{RefundID: "mock_refund_" + req.RefundNo, Mock: true}, nil
}

func TestRefundPayment(t *testing.T) {
	pay := &models.Payment{OutTradeNo: "RENT1", Amount: 58.8}

	t.Run("退款成功并标记支付单已退款", func(t *testing.T) {
		gw := &stubGateway{}
		svc := &stubOrderService{}
		if err := refundPayment(gw, svc, pay); err != nil {
			t.Fatalf("refundPayment err = %v", err)
		}
		if len(gw.refundReqs) != 1 {
			t.Fatalf("应调用一次网关退款, got %d", len(gw.refundReqs))
		}
		req := gw.refundReqs[0]
		if req.RefundNo != RefundNo("RENT1") {
			t.Errorf("退款单号 = %q, 期望固定单号 %q", req.RefundNo, RefundNo("RENT1"))
		}
		if req.TotalFee != pay.Amount || req.RefundFee != pay.Amount {
			t.Errorf("退款金额异常: %+v", req)
		}
		if len(svc.paymentRefunded) != 1 || svc.paymentRefunded[0] != "RENT1" {
			t.Errorf("应标记支付单已退款, got %v", svc.paymentRefunded)
		}
	})

	t.Run("网关失败不标记支付单", func(t *testing.T) {
		gw := &stubGateway{refundErr: errors.New("网关错误")}
		svc := &stubOrderService{}
		if err := refundPayment(gw, svc, pay); err == nil {
			t.Fatal("网关失败应返回错误")
		}
		if len(svc.paymentRefunded) != 0 {
			t.Errorf("网关失败不得标记支付单已退款, got %v", svc.paymentRefunded)
		}
	})
}
