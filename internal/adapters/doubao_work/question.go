package doubao_work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"webAi-bridge/internal/adapters/cdp"
	"webAi-bridge/internal/core"
)

type doubaoQuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type doubaoQuestion struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"` // "single_choice" | "multiple_choice"
	Title     string                 `json:"title"`
	AllowText bool                   `json:"allowText"`
	Options   []doubaoQuestionOption `json:"options"`
}

func formatDoubaoQuestions(qs []doubaoQuestion) string {
	if len(qs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "【中转桥 问题选择器 · 豆包工作版 · 共 %d 题，等待回复】\n", len(qs))
	sb.WriteString("（回复格式提示：请按题号每题一行作答，如 `Q1: 1` 换行 `Q2: 2`；多选写 `Q1: 1,2`；跳过某题写 `Q1: 跳过`；全部跳过直接回复 `跳过`；自定义回答写 `Q1: 你的说明`）\n")
	for i, q := range qs {
		kind := "单选"
		if strings.Contains(strings.ToLower(q.Type), "multi") {
			kind = "多选"
		}
		fmt.Fprintf(&sb, "\nQ%d（%s）：%s\n", i+1, kind, strings.TrimSpace(q.Title))
		for j, opt := range q.Options {
			lbl := strings.TrimSpace(opt.Label)
			desc := strings.TrimSpace(opt.Description)
			if desc != "" {
				fmt.Fprintf(&sb, "  %d. %s — %s\n", j+1, lbl, desc)
			} else {
				fmt.Fprintf(&sb, "  %d. %s\n", j+1, lbl)
			}
		}
		if q.AllowText {
			sb.WriteString("  （或直接填写自定义说明）\n")
		}
	}
	return strings.TrimSpace(sb.String())
}

func composeEffectiveReplyText(st doubaoDOMState) string {
	base := strings.TrimSpace(st.LastText)
	if !st.HasQuestionPanel || len(st.Questions) == 0 {
		return base
	}
	qBlock := formatDoubaoQuestions(st.Questions)
	if base == "" {
		return qBlock
	}
	return base + "\n\n---\n" + qBlock
}

type doubaoQuestionAnswer struct {
	Skip          bool
	OptionIndices []int // 1-based indices into q.Options
	CustomText    string
}

var (
	reDoubaoQMarker       = regexp.MustCompile(`(?i)(?:^|[\r\n\s,，、;；/]+)(?:[-*•][\t ]*)?(?:\*\*|__)?(?:Q[\t ]*(\d+)|第[\t ]*(\d+)[\t ]*题)(?:\*\*|__)?[\t ]*[:：\.、\)\-—][\t ]*`)
	reDoubaoBareNumLine   = regexp.MustCompile(`^\s*(?:[-*•]\s*)?(\d+)\s*[:：\.、\)]\s*(.+)$`)
	reDoubaoGlobalSkip    = regexp.MustCompile(`(?i)^(?:跳过|全部跳过|全跳过|都不选|关闭|skip|skip\s+all)$`)
	reDoubaoSingleSkip    = regexp.MustCompile(`(?i)^(?:跳过|不选|略过|忽略|skip|none|pass)$`)
	reDoubaoOtherPrefix   = regexp.MustCompile(`(?i)^(?:其他|其它|自定义|other)\s*[:：\-—]?\s*(.+)$`)
	reDoubaoOptionPrefix  = regexp.MustCompile(`(?i)^(?:选择|选项|选|option|#)\s*`)
	reDoubaoMultiNumsOnly = regexp.MustCompile(`^(\d+)(?:\s*(?:[,，、/&+]|和|与|以及|\s)\s*(\d+))*\s*$`)
	reDoubaoSingleNumLead = regexp.MustCompile(`^(\d+)(?:$|\s*(?:[\.\)）]|[:：\-—（\(]|$))`)
	reDoubaoTrailingPunct = regexp.MustCompile(`[。！!.,，;；\s]+$`)
)

func doubaoCapRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max]))
}

func doubaoCleanAnswerSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "`")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") && len(s) > 4 {
		s = strings.TrimSpace(s[2 : len(s)-2])
	}
	return s
}

func doubaoFirstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

func parseSingleDoubaoQuestionAnswer(seg string, q doubaoQuestion) doubaoQuestionAnswer {
	seg = doubaoCleanAnswerSegment(seg)
	if seg == "" {
		return doubaoQuestionAnswer{Skip: true}
	}

	first := doubaoCleanAnswerSegment(doubaoFirstNonEmptyLine(seg))
	firstClean := strings.TrimSpace(reDoubaoTrailingPunct.ReplaceAllString(first, ""))
	if reDoubaoSingleSkip.MatchString(firstClean) {
		return doubaoQuestionAnswer{Skip: true}
	}

	if m := reDoubaoOtherPrefix.FindStringSubmatch(seg); len(m) == 2 {
		if custom := doubaoCapRunes(m[1], 490); custom != "" {
			return doubaoQuestionAnswer{CustomText: custom}
		}
	}

	isMulti := strings.Contains(strings.ToLower(q.Type), "multi")
	normFirst := strings.TrimSpace(reDoubaoOptionPrefix.ReplaceAllString(firstClean, ""))

	if isMulti {
		noParen := regexp.MustCompile(`[（\(][^）\)]*[）\)]`).ReplaceAllString(normFirst, " ")
		noParen = strings.TrimSpace(reDoubaoTrailingPunct.ReplaceAllString(noParen, ""))
		if reDoubaoMultiNumsOnly.MatchString(noParen) {
			numRe := regexp.MustCompile(`\d+`)
			seen := make(map[int]bool)
			var indices []int
			for _, tok := range numRe.FindAllString(noParen, -1) {
				n, err := strconv.Atoi(tok)
				if err != nil || n < 1 || n > len(q.Options) || seen[n] {
					continue
				}
				seen[n] = true
				indices = append(indices, n)
			}
			if len(indices) > 0 {
				return doubaoQuestionAnswer{OptionIndices: indices}
			}
		}
	} else {
		if m := reDoubaoSingleNumLead.FindStringSubmatch(normFirst); len(m) == 2 {
			n, err := strconv.Atoi(m[1])
			if err == nil && n >= 1 && n <= len(q.Options) {
				return doubaoQuestionAnswer{OptionIndices: []int{n}}
			}
		}
		if sp := strings.IndexAny(normFirst, " \t"); sp > 0 {
			if n, err := strconv.Atoi(normFirst[:sp]); err == nil && n >= 1 && n <= len(q.Options) {
				rest := strings.ToLower(strings.TrimSpace(normFirst[sp+1:]))
				lbl := strings.ToLower(strings.TrimSpace(q.Options[n-1].Label))
				if lbl != "" && (strings.Contains(rest, lbl) || strings.Contains(lbl, rest)) {
					return doubaoQuestionAnswer{OptionIndices: []int{n}}
				}
			}
		}
	}

	// Option label matching (case-insensitive).
	lowerFirst := strings.ToLower(firstClean)
	if isMulti {
		var matched []int
		for i, opt := range q.Options {
			lbl := strings.ToLower(strings.TrimSpace(opt.Label))
			if len([]rune(lbl)) >= 2 && strings.Contains(lowerFirst, lbl) {
				matched = append(matched, i+1)
			}
		}
		if len(matched) > 0 {
			return doubaoQuestionAnswer{OptionIndices: matched}
		}
	} else {
		bestIdx := 0
		bestLen := 0
		for i, opt := range q.Options {
			lbl := strings.ToLower(strings.TrimSpace(opt.Label))
			if len([]rune(lbl)) < 2 {
				continue
			}
			if lowerFirst == lbl || strings.Contains(lowerFirst, lbl) || (len([]rune(lowerFirst)) >= 3 && strings.Contains(lbl, lowerFirst)) {
				if len(lbl) > bestLen {
					bestLen = len(lbl)
					bestIdx = i + 1
				}
			}
		}
		if bestIdx > 0 {
			return doubaoQuestionAnswer{OptionIndices: []int{bestIdx}}
		}
	}

	return doubaoQuestionAnswer{CustomText: doubaoCapRunes(seg, 490)}
}

func parseDoubaoQuestionAnswers(text string, qs []doubaoQuestion) []doubaoQuestionAnswer {
	n := len(qs)
	if n == 0 {
		return nil
	}
	answers := make([]doubaoQuestionAnswer, n)
	for i := range answers {
		answers[i] = doubaoQuestionAnswer{Skip: true}
	}

	trimmed := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if trimmed == "" {
		return answers
	}

	// 1. Explicit Q1:/第1题: markers.
	matches := reDoubaoQMarker.FindAllStringSubmatchIndex(trimmed, -1)
	if len(matches) > 0 {
		type sliceSpan struct {
			qIdx  int
			start int
			end   int
		}
		var spans []sliceSpan
		for i, loc := range matches {
			numStr := ""
			if loc[2] >= 0 && loc[3] > loc[2] {
				numStr = trimmed[loc[2]:loc[3]]
			} else if loc[4] >= 0 && loc[5] > loc[4] {
				numStr = trimmed[loc[4]:loc[5]]
			}
			qNum, err := strconv.Atoi(numStr)
			if err != nil || qNum < 1 || qNum > n {
				continue
			}
			valStart := loc[1]
			valEnd := len(trimmed)
			if i+1 < len(matches) {
				valEnd = matches[i+1][0]
			}
			spans = append(spans, sliceSpan{qIdx: qNum - 1, start: valStart, end: valEnd})
		}
		if len(spans) > 0 {
			for _, sp := range spans {
				seg := strings.TrimSpace(trimmed[sp.start:sp.end])
				seg = strings.TrimRight(seg, ";；,，")
				answers[sp.qIdx] = parseSingleDoubaoQuestionAnswer(seg, qs[sp.qIdx])
			}
			return answers
		}
	}

	// 2. Global skip ("跳过" / "全部跳过" / "skip").
	plainClean := strings.TrimSpace(reDoubaoTrailingPunct.ReplaceAllString(trimmed, ""))
	if reDoubaoGlobalSkip.MatchString(plainClean) {
		return answers
	}

	// 3. Single-question shortcut.
	if n == 1 {
		answers[0] = parseSingleDoubaoQuestionAnswer(trimmed, qs[0])
		return answers
	}

	// 4. Multi-question without explicit Q markers.
	var lines []string
	for _, ln := range strings.Split(trimmed, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || t == "---" || (strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]")) {
			continue
		}
		lines = append(lines, t)
	}

	// 4a. Numbered lines "1: ..." / "2. ..." covering >= 2 distinct question numbers.
	numbered := make(map[int]string)
	for _, ln := range lines {
		if m := reDoubaoBareNumLine.FindStringSubmatch(ln); len(m) == 3 {
			if qNum, err := strconv.Atoi(m[1]); err == nil && qNum >= 1 && qNum <= n {
				if _, exists := numbered[qNum-1]; !exists {
					numbered[qNum-1] = m[2]
				}
			}
		}
	}
	if len(numbered) >= 2 {
		for idx, seg := range numbered {
			answers[idx] = parseSingleDoubaoQuestionAnswer(seg, qs[idx])
		}
		return answers
	}

	// 4b. Exact line-per-question match.
	if len(lines) == n {
		for i := 0; i < n; i++ {
			answers[i] = parseSingleDoubaoQuestionAnswer(lines[i], qs[i])
		}
		return answers
	}

	// 4c. Compact single-line tokens like "1 2 3" or "1/2/3".
	if len(lines) == 1 {
		toks := regexp.MustCompile(`[\s,，、;；/]+`).Split(lines[0], -1)
		if len(toks) == n {
			allSimple := true
			parsed := make([]doubaoQuestionAnswer, n)
			for i, tok := range toks {
				tClean := strings.TrimSpace(reDoubaoTrailingPunct.ReplaceAllString(tok, ""))
				if reDoubaoSingleSkip.MatchString(tClean) {
					parsed[i] = doubaoQuestionAnswer{Skip: true}
					continue
				}
				if num, err := strconv.Atoi(tClean); err == nil && num >= 1 && num <= len(qs[i].Options) {
					parsed[i] = doubaoQuestionAnswer{OptionIndices: []int{num}}
					continue
				}
				allSimple = false
				break
			}
			if allSimple {
				return parsed
			}
		}
	}

	// 5. Fallback: pass full text to Q1 and treat remaining questions as skipped.
	answers[0] = parseSingleDoubaoQuestionAnswer(trimmed, qs[0])
	return answers
}

const doubaoSingleSkipCustomText = "跳过此题（无特定偏好，由你决定）"

// resolveDoubaoPanelAnswers maps parsed answers to DoubaoWork's interaction_ask_block semantics:
// Doubao's close button ("关闭") dismisses the ENTIRE question panel, while individual questions are
// marked required=true. So we only click close when EVERY question is skipped; when some questions
// are answered, any skipped question is filled with a neutral custom text answer so submission succeeds.
func resolveDoubaoPanelAnswers(answers []doubaoQuestionAnswer) (skipAll bool, resolved []doubaoQuestionAnswer) {
	if len(answers) == 0 {
		return true, nil
	}
	allSkip := true
	for _, ans := range answers {
		if !ans.Skip {
			allSkip = false
			break
		}
	}
	if allSkip {
		return true, answers
	}
	out := make([]doubaoQuestionAnswer, len(answers))
	for i, ans := range answers {
		if ans.Skip {
			out[i] = doubaoQuestionAnswer{CustomText: doubaoSingleSkipCustomText}
		} else {
			out[i] = ans
		}
	}
	return false, out
}

type doubaoQuestionPanelState struct {
	Present       bool `json:"present"`
	CurPage       int  `json:"curPage"`
	Total         int  `json:"total"`
	PrevDisabled  bool `json:"prevDisabled"`
	NextDisabled  bool `json:"nextDisabled"`
	HasSendBtn    bool `json:"hasSendBtn"`
	SendDisabled  bool `json:"sendDisabled"`
	HasTextarea   bool `json:"hasTextarea"`
	Transitioning bool `json:"transitioning"`
}

func (a *Adapter) readQuestionPanelState(ctx context.Context, sess *cdp.CDPSession) (doubaoQuestionPanelState, error) {
	var st doubaoQuestionPanelState
	err := sess.Eval(ctx, `(() => {
	  const closeBtn = document.querySelector('[data-testid="chat_input_question_close_button"]');
	  const sec = closeBtn ? closeBtn.closest('section') : null;
	  if (!sec) return { present: false, curPage: 0, total: 0, prevDisabled: true, nextDisabled: true, hasSendBtn: false, sendDisabled: true, hasTextarea: false, transitioning: false };
	  let curPage = 1, total = 1;
	  for (const sp of sec.querySelectorAll('header span')) {
	    const m = (sp.textContent || '').trim().match(/^(\d+)\s*\/\s*(\d+)$/);
	    if (m) {
	      curPage = parseInt(m[1], 10) || 1;
	      total = parseInt(m[2], 10) || 1;
	      break;
	    }
	  }
	  const prevBtn = sec.querySelector('button[aria-label="上一个"], button[aria-label*="Previous" i]');
	  const nextBtn = sec.querySelector('button[aria-label="下一个"], button[aria-label*="Next" i]');
	  const prevDis = !prevBtn || !!prevBtn.disabled;
	  const nextDis = !nextBtn || !!nextBtn.disabled;
	  const sendBtn = sec.querySelector('[data-testid="chat_input_send_button"]');
	  const sendDis = !sendBtn || !!(sendBtn.disabled || sendBtn.getAttribute('aria-disabled') === 'true');
	  const ta = sec.querySelector('textarea[data-testid="chat_input_input"]');
	  const transitioning = total > 1 && prevDis && nextDis;
	  return {
	    present: true,
	    curPage,
	    total,
	    prevDisabled: prevDis,
	    nextDisabled: nextDis,
	    hasSendBtn: !!sendBtn,
	    sendDisabled: sendDis,
	    hasTextarea: !!ta,
	    transitioning
	  };
	})()`, &st)
	return st, err
}

func (a *Adapter) waitQuestionPanelIdle(ctx context.Context, sess *cdp.CDPSession, timeout time.Duration) (doubaoQuestionPanelState, error) {
	deadline := time.Now().Add(timeout)
	for {
		ps, err := a.readQuestionPanelState(ctx, sess)
		if err != nil {
			return ps, err
		}
		if !ps.Present || !ps.Transitioning || time.Now().After(deadline) {
			return ps, nil
		}
		select {
		case <-ctx.Done():
			return ps, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func (a *Adapter) clickQuestionPanelSend(ctx context.Context, sess *cdp.CDPSession, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		var clicked bool
		err := sess.Eval(ctx, `(() => {
		  const closeBtn = document.querySelector('[data-testid="chat_input_question_close_button"]');
		  const sec = closeBtn ? closeBtn.closest('section') : null;
		  if (!sec) return false;
		  const btn = sec.querySelector('[data-testid="chat_input_send_button"]');
		  if (!btn) return false;
		  if (btn.disabled || btn.getAttribute('aria-disabled') === 'true') return false;
		  btn.click();
		  return true;
		})()`, &clicked)
		if err != nil {
			return false, err
		}
		if clicked {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
}

func (a *Adapter) answerQuestionPanel(ctx context.Context, sess *cdp.CDPSession, pre doubaoDOMState, msg *core.Message) error {
	skipAll, answers := resolveDoubaoPanelAnswers(parseDoubaoQuestionAnswers(msg.Text, pre.Questions))
	total := len(pre.Questions)

	// Snapshot baseline BEFORE interacting with the question panel so Doubao's follow-up reply is cleanly detected.
	a.mu.Lock()
	a.hasBaseline = true
	a.baselineHref = pre.Href
	a.baselineSendCount = pre.SendCount
	a.baselineRecvCount = pre.RecvCount
	a.baselineLastText = composeEffectiveReplyText(pre)
	a.baselineLastAttachSig = pre.LastAttachSig
	a.candidateText = ""
	a.candidateAttachSig = ""
	a.stableTicks = 0
	a.sawStreaming = false
	a.awaitingReply = true
	a.awaitingManualLocal = msg.Source == "desktop-workbench"
	a.mu.Unlock()

	resetAwait := func() {
		a.mu.Lock()
		a.awaitingReply = false
		a.awaitingManualLocal = false
		a.sawStreaming = false
		a.mu.Unlock()
	}

	psInit, err := a.waitQuestionPanelIdle(ctx, sess, 2*time.Second)
	if err != nil {
		resetAwait()
		a.dropSession(sess, err.Error())
		return err
	}
	if !psInit.Present {
		resetAwait()
		return errors.New("doubao_work question panel closed before answering")
	}

	// 0. If every question is skipped, click the close button ("关闭") to dismiss the panel.
	if skipAll {
		var closed bool
		err := sess.Eval(ctx, `(() => {
		  const b = document.querySelector('[data-testid="chat_input_question_close_button"]');
		  if (!b || b.disabled) return false;
		  b.click();
		  return true;
		})()`, &closed)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !closed {
			resetAwait()
			return errors.New("doubao_work question panel close button not clickable")
		}
		closeDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(closeDeadline) {
			psCheck, cErr := a.readQuestionPanelState(ctx, sess)
			if cErr != nil || !psCheck.Present {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		if a.logger != nil {
			a.logger.Logf("doubao_work skipped/closed question panel (%d question(s)) for msg %s", total, msg.ID)
		}
		return nil
	}

	// 1. Reset pagination to question 1 so indices align deterministically.
	for tries := 0; tries < total+3; tries++ {
		ps, err := a.waitQuestionPanelIdle(ctx, sess, 1500*time.Millisecond)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !ps.Present {
			resetAwait()
			return errors.New("doubao_work question panel closed before answering")
		}
		if ps.CurPage <= 1 || ps.PrevDisabled {
			break
		}
		var moved bool
		_ = sess.Eval(ctx, `(() => {
		  const sec = document.querySelector('[data-testid="chat_input_question_close_button"]')?.closest('section');
		  const b = sec?.querySelector('button[aria-label="上一个"], button[aria-label*="Previous" i]');
		  if (!b || b.disabled) return false;
		  b.click();
		  return true;
		})()`, &moved)
		if !moved {
			break
		}
		stepWait := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(stepWait) {
			psNow, stErr := a.readQuestionPanelState(ctx, sess)
			if stErr != nil || !psNow.Present || (psNow.CurPage < ps.CurPage && !psNow.Transitioning) {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(120 * time.Millisecond):
			}
		}
	}

	// 2. Step through each question in order.
	for i := 0; i < total; i++ {
		psBefore, err := a.waitQuestionPanelIdle(ctx, sess, 2*time.Second)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !psBefore.Present {
			break
		}

		q := pre.Questions[i]
		ans := answers[i]
		if len(ans.OptionIndices) > 0 {
			optClicked := 0
			for clickPos, idx := range ans.OptionIndices {
				optID := ""
				if idx >= 1 && idx <= len(q.Options) {
					optID = strings.TrimSpace(q.Options[idx-1].ID)
				}
				optIDJSON, _ := json.Marshal(optID)
				var clickedOne bool
				err := sess.Eval(ctx, fmt.Sprintf(`(() => {
				  const sec = document.querySelector('[data-testid="chat_input_question_close_button"]')?.closest('section');
				  if (!sec) return false;
				  const optID = %s;
				  const idx = %d;
				  const inputs = Array.from(sec.querySelectorAll('fieldset input[type="radio"], fieldset input[type="checkbox"]'));
				  let target = optID ? inputs.find(el => (el.value || '').trim() === optID) : null;
				  if (!target && idx >= 1 && idx <= inputs.length) {
				    target = inputs[idx - 1];
				  }
				  if (!target) return false;
				  if (target.type === 'checkbox' && target.checked) return true;
				  target.click();
				  return true;
				})()`, string(optIDJSON), idx), &clickedOne)
				if err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
				if clickedOne {
					optClicked++
				}
				// Space out multi-select clicks so React commits each toggle before the next click.
				delay := 180 * time.Millisecond
				if clickPos == len(ans.OptionIndices)-1 {
					// On single-select radio, Doubao auto-advances after ~350-500ms; wait briefly before checking page.
					if !strings.Contains(strings.ToLower(q.Type), "multi") {
						delay = 550 * time.Millisecond
					} else {
						delay = 250 * time.Millisecond
					}
				}
				select {
				case <-ctx.Done():
					resetAwait()
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			if a.logger != nil && len(ans.OptionIndices) > 1 {
				a.logger.Logf("doubao_work Q%d multi-select clicked %d/%d options %v", i+1, optClicked, len(ans.OptionIndices), ans.OptionIndices)
			}

			// If the panel did not auto-advance/auto-submit (e.g. multi-select checkbox or final question),
			// click the question panel's own send/next button.
			psMid, midErr := a.waitQuestionPanelIdle(ctx, sess, 1200*time.Millisecond)
			if midErr == nil && psMid.Present && psMid.CurPage <= psBefore.CurPage {
				if _, err := a.clickQuestionPanelSend(ctx, sess, 2*time.Second); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
			}
		} else {
			// Custom text (or single-question skip fallback) into the panel's textarea.
			custom := strings.TrimSpace(ans.CustomText)
			if custom == "" {
				custom = doubaoSingleSkipCustomText
			}
			var focusedTA bool
			err := sess.Eval(ctx, `(() => {
			  const sec = document.querySelector('[data-testid="chat_input_question_close_button"]')?.closest('section');
			  const ta = sec?.querySelector('textarea[data-testid="chat_input_input"]');
			  if (!ta) return false;
			  ta.focus();
			  ta.select();
			  return true;
			})()`, &focusedTA)
			if err != nil {
				resetAwait()
				a.dropSession(sess, err.Error())
				return err
			}
			if focusedTA {
				if err := sess.InsertText(ctx, custom); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
				select {
				case <-ctx.Done():
					resetAwait()
					return ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
				if _, err := a.clickQuestionPanelSend(ctx, sess, 2*time.Second); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
			} else if i < total-1 {
				_ = sess.Eval(ctx, `(() => {
				  const sec = document.querySelector('[data-testid="chat_input_question_close_button"]')?.closest('section');
				  const b = sec?.querySelector('button[aria-label="下一个"], button[aria-label*="Next" i]');
				  if (b && !b.disabled) b.click();
				})()`, nil)
			}
		}

		// Wait for page transition (non-last) or panel dismissal (last).
		stepDeadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(stepDeadline) {
			psAfter, stErr := a.readQuestionPanelState(ctx, sess)
			if stErr != nil || !psAfter.Present {
				break
			}
			if i < total-1 && psAfter.CurPage > psBefore.CurPage && !psAfter.Transitioning {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	// 3. Final safety submit if the panel is still open with an enabled send button.
	psFinal, err := a.waitQuestionPanelIdle(ctx, sess, 1200*time.Millisecond)
	if err == nil && psFinal.Present {
		_, _ = a.clickQuestionPanelSend(ctx, sess, 1500*time.Millisecond)
		closeDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(closeDeadline) {
			psCheck, cErr := a.readQuestionPanelState(ctx, sess)
			if cErr != nil || !psCheck.Present {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	after, afterErr := a.readDOMState(ctx, sess)
	if afterErr == nil && after.HasQuestionPanel {
		resetAwait()
		return errors.New("doubao_work question panel did not submit")
	}

	if a.logger != nil {
		a.logger.Logf("doubao_work answered question panel (%d question(s)) for msg %s", total, msg.ID)
	}
	return nil
}
