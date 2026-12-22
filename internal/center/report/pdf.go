package report

import (
	"bytes"
	"embed"
	"fmt"
	"strings"

	"github.com/go-pdf/fpdf"
)

//go:embed fonts/NotoSans.ttf
var fontFiles embed.FS

const (
	pdfMargin    = 10.0
	pdfBottom    = 200.0
	pdfLine      = 3.3
	pdfFontSize  = 6.5
	pdfCellInset = 1.0
)

var pdfWidths = []float64{38, 27, 41, 11, 10, 17, 17, 17, 23, 22, 16, 19, 17}
var pdfHeaders = []string{"ISP", "Node", "Plan", "Tests", "Fail", "Avg down", "p95 down", "Delivered", "Worst UTC", "Gap (min)", "IP changes", "Est. empty slots", "Heartbeat alerts"}

// pdfTable is one table layout. Widths always add up to the 275 mm printable width.
type pdfTable struct {
	widths  []float64
	headers []string
	intro   string
}

var pdfMainTable = pdfTable{widths: pdfWidths, headers: pdfHeaders}

const pdfPeriodIntro = "Plan periods (UTC). Each sample uses the plan version and targets effective at its own timestamp, so later plan edits never change closed periods. Tests and failures are separate counts; samples down and up count measured speeds per direction; servers is the distinct server count. A period without a matched plan shows no plan figures; its expected values are node targets, labelled separately. / Giai đoạn gói cước (UTC). Mỗi mẫu dùng phiên bản gói và mục tiêu có hiệu lực tại thời điểm đo, nên việc sửa gói sau này không thay đổi các giai đoạn đã đóng. Số lần đo và số lỗi là hai số riêng; số mẫu tải xuống và tải lên là số tốc độ đo được theo từng chiều; máy chủ là số máy chủ khác nhau. Giai đoạn không có gói khớp không hiển thị số liệu gói; giá trị kỳ vọng là mục tiêu của nút, được ghi nhãn riêng."

var pdfPeriodTable = pdfTable{
	widths: []float64{36, 34, 20, 14, 14, 15, 12, 20, 20, 32, 18, 22, 18},
	headers: []string{"ISP / Node (Nhà mạng / Nút)", "Effective UTC (Hiệu lực)", "Quality (Chất lượng)", "Engine (Công cụ)", "Tests / Fail (Đo / Lỗi)",
		"Samples down / up (Mẫu)", "Servers (Máy chủ)", "Avg down / up Mbps (TB)", "p95 down / up Mbps", "Plan down / up (Gói cước)",
		"Plan % down / up (% gói)", "Expected down / up (Kỳ vọng)", "Expected % down / up (% kỳ vọng)"},
	intro: pdfPeriodIntro,
}

// PDF renders the report with an embedded Unicode font and wraps long table values.
func PDF(r Report) ([]byte, error) {
	font, err := fontFiles.ReadFile("fonts/NotoSans.ttf")
	if err != nil {
		return nil, err
	}
	pdf := fpdf.New("L", "mm", "A4", "")
	pdf.AddUTF8FontFromBytes("NotoSans", "", font)
	pdf.SetMargins(pdfMargin, pdfMargin, pdfMargin)
	pdf.SetAutoPageBreak(false, pdfMargin)
	pdf.SetCompression(false)
	pdf.SetFont("NotoSans", "", pdfFontSize)
	if err := pdf.Error(); err != nil {
		return nil, err
	}
	pdfPage(pdf, r)
	if len(r.Rows) == 0 {
		pdf.SetXY(pdfMargin, pdf.GetY()+4)
		pdf.MultiCell(275, 5, "No tests reported this month. / Không có phép đo nào trong tháng này.", "", "L", false)
	}
	for _, row := range r.Rows {
		if err := drawPDFRow(pdf, r, pdfRowValues(row)); err != nil {
			return nil, err
		}
	}
	if err := pdfPeriodSection(pdf, r); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := pdf.Output(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func pdfPage(pdf *fpdf.Fpdf, r Report) { pdfTablePage(pdf, r, pdfMainTable) }

// pdfTablePage starts a page with the bilingual title, the evidence note and the given table header.
func pdfTablePage(pdf *fpdf.Fpdf, r Report, t pdfTable) {
	pdf.AddPage()
	pdf.SetFont("NotoSans", "", 9)
	pdf.CellFormat(275, 7, pdfTitle(r), "", 1, "L", false, 0, "")
	pdf.SetFont("NotoSans", "", pdfFontSize)
	pdf.MultiCell(275, pdfLine, pdfTitleVI(r), "", "L", false)
	pdf.MultiCell(275, pdfLine, r.evidenceNote(), "", "L", false)
	pdf.SetY(pdf.GetY() + 2)
	pdfTableHeader(pdf, t)
}

func pdfTableHeader(pdf *fpdf.Fpdf, t pdfTable) {
	if t.intro != "" {
		pdf.SetX(pdfMargin)
		pdf.MultiCell(275, pdfLine, t.intro, "", "L", false)
		pdf.SetY(pdf.GetY() + 1)
	}
	lines, height := pdfMeasureWidths(pdf, t.widths, t.headers)
	pdfDrawCellsWidths(pdf, t.widths, lines, height, true)
}

// pdfStartSection continues on the current page when a header and a few rows fit, else on a new page.
func pdfStartSection(pdf *fpdf.Fpdf, r Report, t pdfTable) {
	if pdf.GetY()+30 > pdfBottom {
		pdfTablePage(pdf, r, t)
		return
	}
	pdf.SetY(pdf.GetY() + 4)
	pdfTableHeader(pdf, t)
}

// pdfPeriodSection draws every plan period from the shared export projection.
func pdfPeriodSection(pdf *fpdf.Fpdf, r Report) error {
	var rows [][]string
	for _, e := range exportRecords(r) {
		if e.scope == ExportScopePeriod {
			rows = append(rows, e.pdfValues())
		}
	}
	if len(rows) == 0 {
		pdfNoPeriods(pdf)
		return pdf.Error()
	}
	pdfStartSection(pdf, r, pdfPeriodTable)
	for _, values := range rows {
		if err := drawPDFTableRow(pdf, r, pdfPeriodTable, values); err != nil {
			return err
		}
	}
	return pdf.Error()
}

func pdfNoPeriods(pdf *fpdf.Fpdf) {
	if pdf.GetY()+10 > pdfBottom {
		pdf.AddPage()
	}
	pdf.SetXY(pdfMargin, pdf.GetY()+4)
	pdf.MultiCell(275, 5, "No plan periods this month. / Không có giai đoạn gói cước trong tháng này.", "", "L", false)
}

func pdfTitle(r Report) string {
	partial := ""
	if r.Partial {
		partial = " - partial month"
	}
	return fmt.Sprintf("Monthly ISP and plan report %s (UTC)%s - engine: %s", r.Month, partial, exportEngine(r))
}

func pdfTitleVI(r Report) string {
	partial := ""
	if r.Partial {
		partial = " - tháng chưa trọn"
	}
	return fmt.Sprintf("Báo cáo hằng tháng về nhà mạng và gói cước %s (UTC)%s - công cụ đo: %s", r.Month, partial, exportEngine(r))
}

func pdfRowValues(row Row) []string {
	return []string{row.ISP, row.Node, planName(row.Plan), fmt.Sprint(row.Tests), fmt.Sprint(row.Failures), num(row.AvgDown), num(row.P95Down),
		num(row.DeliveredPct), hours(row.WorstHours), countText(row.MeasurementGapMin), fmt.Sprint(row.IPChanges), countText(row.EstimatedEmptySlots), countText(row.HeartbeatAlerts)}
}

func drawPDFRow(pdf *fpdf.Fpdf, report Report, values []string) error {
	return drawPDFTableRow(pdf, report, pdfMainTable, values)
}

// drawPDFTableRow breaks to a new page, repeating the table header, when the row does not fit.
func drawPDFTableRow(pdf *fpdf.Fpdf, report Report, t pdfTable, values []string) error {
	lines, height := pdfMeasureWidths(pdf, t.widths, values)
	if pdf.GetY()+height > pdfBottom {
		pdfTablePage(pdf, report, t)
	}
	pdfDrawCellsWidths(pdf, t.widths, lines, height, false)
	return pdf.Error()
}

func pdfMeasureWidths(pdf *fpdf.Fpdf, widths []float64, values []string) ([][]string, float64) {
	lines := make([][]string, len(values))
	maxLines := 1
	for i, value := range values {
		lines[i] = pdf.SplitText(strings.ToValidUTF8(value, "�"), widths[i]-2*pdfCellInset)
		if len(lines[i]) == 0 {
			lines[i] = []string{""}
		}
		maxLines = max(maxLines, len(lines[i]))
	}
	return lines, float64(maxLines)*pdfLine + 2
}

func pdfDrawCellsWidths(pdf *fpdf.Fpdf, widths []float64, lines [][]string, height float64, header bool) {
	x, y := pdf.GetX(), pdf.GetY()
	for i, width := range widths {
		if header {
			pdf.SetFillColor(235, 239, 244)
			pdf.Rect(x, y, width, height, "DF")
		} else {
			pdf.Rect(x, y, width, height, "D")
		}
		for j, line := range lines[i] {
			pdf.Text(x+pdfCellInset, y+2.8+float64(j)*pdfLine, line)
		}
		x += width
	}
	pdf.SetXY(pdfMargin, y+height)
}
