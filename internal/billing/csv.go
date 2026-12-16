package billing

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
)

// Names, notes and model identifiers can come from other users. Keep
// spreadsheet software from interpreting them as formulas on import.
func csvText(s string) string {
	if t := strings.TrimSpace(s); t != "" && strings.ContainsAny(t[:1], "=+-@") {
		return "'" + s
	}
	return s
}

// WriteCSV retains the organization portal's column order. Platform
// exports also show the organization name beside its ID.
func (report Report) WriteCSV(w io.Writer, includeOrgName bool) {
	_, _ = io.WriteString(w, "\ufeff")
	c := csv.NewWriter(w)
	c.UseCRLF = true
	defer c.Flush()
	columns := []string{"入账时间（北京时间）", "流水 ID", "组织 ID"}
	if includeOrgName {
		columns = append(columns, "组织名称")
	}
	_ = c.Write(append(columns, "类型", "币种", "充值金额", "消费金额", "密钥 ID", "密钥名称", "密钥掩码", "模型", "输入 Token", "输出 Token", "输入单价（每百万 Token）", "输出单价（每百万 Token）", "模型系数", "组织系数", "备注", "其中缓存读取 Token", "其中推理 Token", "缓存读取单价（每百万 Token）", "推理单价（每百万 Token）"))
	for _, e := range report.Entries {
		kind, credit, charge := "消费", "", e.Amount
		if e.Kind == "credit" {
			kind, credit, charge = "充值", e.Amount, ""
		}
		row := []string{e.At.In(Shanghai).Format("2006-01-02 15:04:05.000000"), e.ID, e.OrgID}
		if includeOrgName {
			row = append(row, csvText(e.OrgName))
		}
		if c.Write(append(row, kind, report.Currency, credit, charge,
			e.KeyID, csvText(e.KeyName), e.Masked, csvText(e.Model), strconv.FormatInt(e.Input, 10), strconv.FormatInt(e.Output, 10),
			e.InputRate, e.OutputRate, e.ModelFactor, e.OrgFactor, csvText(e.Note),
			strconv.FormatInt(e.CachedTokens, 10), strconv.FormatInt(e.ReasoningTokens, 10), e.CachedInputRate, e.ReasoningRate)) != nil {
			return
		}
	}
}
