package main

import (
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

const (
	dialogHintButtons = "Tab/←→ move · Enter presses ▶ · Esc cancels"
	dialogHintResult  = "Esc closes"
	dialogHintDetails = " · d details"
	dialogHintScroll  = " · PgUp/PgDn scroll"
	dialogMaxWidth    = 80
	dialogMinWidth    = 50
)

var (
	dialogButtonFocused = tcell.StyleDefault.Background(tview.Styles.PrimitiveBackgroundColor).Foreground(tview.Styles.PrimaryTextColor).Reverse(true).Bold(true)
	dialogButtonIdle    = tcell.StyleDefault.Background(tview.Styles.PrimitiveBackgroundColor).Foreground(tview.Styles.PrimaryTextColor).Dim(true)
)

func dialogButtonLabel(label string, focused bool) string {
	if focused {
		return "▶ " + label + " ◀"
	}
	return "  " + label + "  "
}

// styleDialogButtons applies shared focus styling and Left/Right button navigation.
func styleDialogButtons(form *tview.Form) {
	form.SetButtonStyle(dialogButtonIdle).SetButtonActivatedStyle(dialogButtonFocused).SetButtonsAlign(tview.AlignCenter)
	for i := 0; i < form.GetButtonCount(); i++ {
		button := form.GetButton(i)
		label := button.GetLabel()
		button.SetLabel(dialogButtonLabel(label, false))
		button.SetFocusFunc(func() { button.SetLabel(dialogButtonLabel(label, true)) })
		button.SetBlurFunc(func() { button.SetLabel(dialogButtonLabel(label, false)) })
	}
	form.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if _, button := form.GetFocusedItemIndex(); button >= 0 {
			switch event.Key() {
			case tcell.KeyLeft:
				return tcell.NewEventKey(tcell.KeyBacktab, 0, tcell.ModNone)
			case tcell.KeyRight:
				return tcell.NewEventKey(tcell.KeyTab, 0, tcell.ModNone)
			}
		}
		return event
	})
}

type dialog struct {
	column             *tview.Flex
	body, notice, hint *tview.TextView
	form               *tview.Form
	bodyText, hintText string
	details            string
	detailsOpen        bool
}

func newDialog(title, body string, form *tview.Form, details string) *dialog {
	d := &dialog{form: form, bodyText: body, details: details, hintText: dialogHintResult}
	d.body = tview.NewTextView().SetWrap(true).SetWordWrap(true).SetScrollable(true).SetText(body)
	d.notice = tview.NewTextView().SetWrap(true).SetWordWrap(true)
	d.notice.SetTextStyle(tcell.StyleDefault.Bold(true).Foreground(tcell.ColorRed))
	if form != nil {
		d.hintText = dialogHintButtons
		styleDialogButtons(form)
		form.SetItemPadding(1).SetBorder(false).SetBorderPadding(0, 0, 0, 0)
	}
	if details != "" {
		d.hintText += dialogHintDetails
	}
	d.hint = tview.NewTextView().SetWrap(true).SetWordWrap(true).SetText(d.hintText).SetTextStyle(tcell.StyleDefault.Dim(true))
	d.column = tview.NewFlex().SetDirection(tview.FlexRow).AddItem(d.body, 0, 1, form == nil)
	if form != nil {
		d.column.AddItem(nil, 1, 0, false).AddItem(d.notice, 0, 0, false).AddItem(form, 1, 0, true)
	}
	d.column.AddItem(d.hint, 1, 0, false)
	d.column.SetBorder(true).SetTitle(" "+strings.TrimSpace(title)+" ").SetBorderPadding(0, 0, 1, 1)
	d.column.SetInputCapture(func(event *tcell.EventKey) *tcell.EventKey {
		if d.form != nil && (event.Key() == tcell.KeyPgUp || event.Key() == tcell.KeyPgDn) {
			d.body.InputHandler()(event, func(tview.Primitive) {})
			return nil
		}
		if event.Key() == tcell.KeyRune && event.Rune() == 'd' && d.details != "" {
			d.detailsOpen = !d.detailsOpen
			text := d.bodyText
			if d.detailsOpen {
				text += "\n\nDetails (d hides):\n" + d.details
			}
			d.body.SetText(text)
			return nil
		}
		return event
	})
	return d
}

func (d *dialog) setNotice(text string) { d.notice.SetText(text) }

func (d *dialog) page() tview.Primitive {
	return &dialogFrame{Box: tview.NewBox(), content: d.column, size: d.size}
}

func (d *dialog) size(maxWidth, maxHeight int) (int, int) {
	width := max(textWidth(d.body.GetText(false)), textWidth(d.hintText)) + 4
	if d.form != nil {
		width = max(width, dialogMinWidth)
	}
	width = min(width, dialogMaxWidth, maxWidth)
	inner := max(width-4, 1)
	rows := 2
	bodyRows := wrappedRows(d.body.GetText(false), inner)
	noticeRows := wrappedRows(d.notice.GetText(false), inner)
	if d.form != nil {
		formRows := 1 + 2*d.form.GetFormItemCount()
		d.column.ResizeItem(d.form, formRows, 0)
		rows += 1 + formRows
	}
	hint := d.hintText
	if d.form != nil && rows+wrappedRows(hint, inner)+noticeRows+bodyRows > maxHeight {
		hint += dialogHintScroll
	}
	d.hint.SetText(hint)
	hintRows := wrappedRows(hint, inner)
	d.column.ResizeItem(d.hint, hintRows, 0)
	rows += hintRows
	if d.form != nil {
		noticeRows = min(noticeRows, max(maxHeight-rows, 0))
		d.column.ResizeItem(d.notice, noticeRows, 0)
		rows += noticeRows
	}
	return width, rows + bodyRows
}

func wrappedRows(text string, width int) int {
	if text == "" {
		return 0
	}
	rows := 0
	for _, line := range strings.Split(text, "\n") {
		rows += max(1, len(tview.WordWrap(tview.Escape(line), width)))
	}
	return rows
}

func textWidth(text string) int {
	widest := 0
	for _, line := range strings.Split(text, "\n") {
		widest = max(widest, tview.TaggedStringWidth(tview.Escape(line)))
	}
	return widest
}

type dialogFrame struct {
	*tview.Box
	content tview.Primitive
	size    func(maxWidth, maxHeight int) (int, int)
}

func (f *dialogFrame) Draw(screen tcell.Screen) {
	x, y, width, height := f.GetRect()
	for row := y; row < y+height; row++ {
		for col := x; col < x+width; col++ {
			primary, combining, style, _ := screen.GetContent(col, row)
			if primary == 0 {
				continue
			}
			screen.SetContent(col, row, primary, combining, style.Dim(true))
		}
	}
	maxWidth, maxHeight := max(width-2, 1), max(height-2, 1)
	w, h := f.size(maxWidth, maxHeight)
	w, h = max(min(w, maxWidth), 1), max(min(h, maxHeight), 1)
	left, top := x+(width-w)/2, y+(height-h)/2
	bg := tcell.StyleDefault.Background(tview.Styles.PrimitiveBackgroundColor)
	for row := top; row < top+h; row++ {
		for col := left; col < left+w; col++ {
			screen.SetContent(col, row, ' ', nil, bg)
		}
	}
	f.content.SetRect(left, top, w, h)
	f.content.Draw(screen)
}

func (f *dialogFrame) Focus(delegate func(tview.Primitive)) { delegate(f.content) }
func (f *dialogFrame) HasFocus() bool                       { return f.content.HasFocus() }
func (f *dialogFrame) PasteHandler() func(string, func(tview.Primitive)) {
	return f.content.PasteHandler()
}
func (f *dialogFrame) MouseHandler() func(tview.MouseAction, *tcell.EventMouse, func(tview.Primitive)) (bool, tview.Primitive) {
	handler := f.content.MouseHandler()
	return func(action tview.MouseAction, event *tcell.EventMouse, setFocus func(tview.Primitive)) (bool, tview.Primitive) {
		return handler(action, event, func(target tview.Primitive) {
			// A click on the text leaves the keyboard with the buttons.
			if _, text := target.(*tview.TextView); !text {
				setFocus(target)
			}
		})
	}
}
func (f *dialogFrame) InputHandler() func(*tcell.EventKey, func(tview.Primitive)) {
	return f.WrapInputHandler(func(event *tcell.EventKey, setFocus func(tview.Primitive)) {
		if handler := f.content.InputHandler(); handler != nil {
			handler(event, setFocus)
		}
	})
}
