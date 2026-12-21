package report

import (
	"fmt"
	"strconv"
	"time"
)

// Evidence describes the measurement window. Speed tests cannot verify reachability.
type Evidence struct {
	Through                  time.Time `json:"through"`
	Source                   string    `json:"source"`
	Scope                    string    `json:"scope"`
	MeasurementISP           string    `json:"measurementIsp"`
	HeartbeatScope           string    `json:"heartbeatScope"`
	HeartbeatISP             string    `json:"heartbeatIsp"`
	CapMinutes               int       `json:"capMinutes"`
	Rounding                 string    `json:"rounding"`
	Availability             string    `json:"availability"`
	ConfirmedOutageIntervals int       `json:"confirmedOutageIntervals"`
}

func measurementEvidence(now, to time.Time) Evidence {
	if now.Before(to) {
		to = now
	}
	return Evidence{
		Through: to, Source: "speed_tests", Scope: "node_engine", MeasurementISP: "failure_time",
		HeartbeatScope: "node_all_engines", HeartbeatISP: "ip_history_then_event",
		CapMinutes: 1440, Rounding: "nearest_minute_per_isp_node",
		Availability: "unknown", ConfirmedOutageIntervals: 0,
	}
}

// Each export carries both explanations, including unattended mail with no browser locale.
func (r Report) evidenceNote() string {
	e := r.Evidence
	engine := r.Engine
	if engine == "" {
		engine = "primary"
	}
	return fmt.Sprintf("UTC [%s, %s) · %s\n", r.From.Format(time.RFC3339Nano), e.Through.Format(time.RFC3339Nano), engine) +
		fmt.Sprintf("Availability %s. Confirmed outage intervals: %d. Measurement gap: failed test to next test on the same node and engine or cutoff. Cap %d min per failure. Round each ISP/node total to the nearest minute.\n", e.Availability, e.ConfirmedOutageIntervals, e.CapMinutes) +
		"Speed tests and heartbeats cannot prove Internet availability. Assign gaps to the ISP at failure. Estimated empty slots and alerts add no minutes. Blank or — means unknown.\n" +
		"Heartbeat alerts apply to the node across all engines. Do not sum across engines. Use IP history at alert opening, then the recorded ISP only if history is absent.\n" +
		fmt.Sprintf("Chưa xác định khả năng kết nối. Số lần mất kết nối đã xác nhận: %d. Khoảng trống đo từ lần đo lỗi đến lần đo tiếp theo trên cùng node và bộ đo hoặc hết kỳ. Tối đa %d phút mỗi lần lỗi. Làm tròn tổng theo nhà mạng và node đến phút gần nhất.\n", e.ConfirmedOutageIntervals, e.CapMinutes) +
		"Đo tốc độ và heartbeat không chứng minh khả năng kết nối Internet. Khoảng trống thuộc nhà mạng lúc đo lỗi. Khung giờ trống ước tính và cảnh báo không cộng thêm phút. Ô trống hoặc — nghĩa là chưa rõ.\n" +
		"Cảnh báo mất heartbeat tính theo node cho mọi bộ đo. Không cộng giữa các bộ đo. Dùng lịch sử IP lúc mở cảnh báo. Chỉ dùng nhà mạng lưu trong cảnh báo khi thiếu lịch sử."
}

func countCell(n *int) string {
	if n == nil {
		return ""
	}
	return strconv.Itoa(*n)
}

func countText(n *int) string {
	if n == nil {
		return "—"
	}
	return strconv.Itoa(*n)
}
