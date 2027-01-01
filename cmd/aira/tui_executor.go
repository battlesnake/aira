package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"aira/internal/core"
	"aira/internal/daemon"
	"aira/internal/runner"
	"aira/internal/store"
)

const tuiRefreshDebounce = 250 * time.Millisecond

type tuiMessageKind uint8

const (
	msgFetchResult tuiMessageKind = iota + 1
	msgWatchBatch
	msgEOF
	msgWatchError
	msgPaletteResult
	msgRefreshDue
	msgDetailResult
	msgExecuteResume
	msgBoardSearchResult
	msgBoardGetResult
	msgBoardDetailDue
	msgBoardTranslateResult
)

type tuiMessage struct {
	Kind           tuiMessageKind
	Fetch          fetchResult
	Events         []store.WatchEvent
	Cursor         int64
	Code           string
	PaletteResult  string
	PaletteDetails string
	PaletteOutcome paletteOutcome
	PaletteData    json.RawMessage
	View           tuiView
	Detail         detailResult
	BoardSearch    boardSearchFetch
	BoardGet       boardGetFetch
	Translate      translateResult
}

type paletteSendEvidence uint8

const (
	paletteSendUnprovable paletteSendEvidence = iota
	paletteSendNotSent
	paletteSendMayHaveBeenSent
)

type paletteDispatchAttempt struct {
	Response     core.Response
	Err          error
	Send         paletteSendEvidence
	Malformed    bool
	Evidenceless bool
}

type paletteResult struct {
	Outcome paletteOutcome
	Text    string
	Details string
	Data    json.RawMessage // the reply of an applied request
}

type paletteOutcomeDispatcher interface {
	DispatchPalette(context.Context, daemon.WorktreeScope, core.Request) paletteDispatchAttempt
}

type tuiJob struct {
	View       tuiView
	Generation int
	Palette    *core.Request
	DetailID   string
	Search     string
	Get        string
}

type tuiExecutor struct {
	ctx               context.Context
	dispatcher        Dispatcher
	executeDispatcher Dispatcher
	scope             daemon.WorktreeScope
	mu                sync.Mutex
	queue             []tuiCmd
	wake              chan struct{}
	jobs              chan tuiJob
	messages          chan tuiMessage
	reconnect         chan struct{}
	wg                sync.WaitGroup
	translator        boardTranslator
}

func newTUIExecutorWithWatch(ctx context.Context, dispatcher, executeDispatcher Dispatcher, scope daemon.WorktreeScope, workers int, watch bool) *tuiExecutor {
	if workers < 1 {
		workers = 1
	}
	executor := &tuiExecutor{
		ctx: ctx, dispatcher: dispatcher, executeDispatcher: executeDispatcher, scope: scope,
		wake: make(chan struct{}, 1), jobs: make(chan tuiJob, workers*2),
		messages: make(chan tuiMessage, 64), reconnect: make(chan struct{}, 1),
		translator: boardTranslatorFactory(),
	}
	executor.wg.Add(1)
	go executor.commandLoop()
	for i := 0; i < workers; i++ {
		executor.wg.Add(1)
		go executor.worker()
	}
	if watch {
		executor.wg.Add(1)
		go func() {
			defer executor.wg.Done()
			runTUIWatchLoop(ctx, dispatcher, scope, executor.messages, executor.reconnect)
		}()
	}
	return executor
}

// submit appends losslessly to the command queue and wakes the command loop.
func (e *tuiExecutor) submit(command tuiCmd) bool {
	e.mu.Lock()
	e.queue = append(e.queue, command)
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return true
}

func (e *tuiExecutor) wait() { e.wg.Wait() }

func (e *tuiExecutor) enqueueJob(job tuiJob) bool {
	select {
	case e.jobs <- job:
		return true
	case <-e.ctx.Done():
		return false
	}
}

func (e *tuiExecutor) commandLoop() {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.wake:
		}
		e.mu.Lock()
		commands := e.queue
		e.queue = nil
		e.mu.Unlock()
		for _, command := range commands {
			switch command.Kind {
			case cmdFetch:
				if !e.enqueueJob(tuiJob{View: command.View, Generation: command.Generation, DetailID: command.DetailID}) {
					return
				}
			case cmdPalette:
				if !e.enqueueJob(tuiJob{Palette: command.Palette}) {
					return
				}
			case cmdBoardSearch:
				if !e.enqueueJob(tuiJob{Search: command.Search}) {
					return
				}
			case cmdBoardGet:
				if !e.enqueueJob(tuiJob{Get: command.Search}) {
					return
				}
			case cmdScheduleRefresh:
				delay := tuiRefreshDebounce
				if command.Backoff > 0 {
					delay = command.Backoff
				}
				e.wg.Add(1)
				go e.deliverAfter(delay, tuiMessage{Kind: msgRefreshDue, View: command.View})
			case cmdReconnect:
				e.wg.Add(1)
				go e.reconnectAfter(command.Backoff)
			case cmdBoardDetailDebounce:
				e.wg.Add(1)
				go e.deliverAfter(tuiRefreshDebounce, tuiMessage{Kind: msgBoardDetailDue})
			case cmdBoardTranslate:
				e.wg.Add(1)
				go e.translate(command.TranslateID)
			}
		}
	}
}

func (e *tuiExecutor) deliverAfter(delay time.Duration, message tuiMessage) {
	defer e.wg.Done()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		e.deliver(message)
	case <-e.ctx.Done():
	}
}

func (e *tuiExecutor) reconnectAfter(upper time.Duration) {
	defer e.wg.Done()
	if !waitWatchBackoff(e.ctx, upper) {
		return
	}
	select {
	case e.reconnect <- struct{}{}:
	case <-e.ctx.Done():
	}
}

func (e *tuiExecutor) translate(id string) {
	defer e.wg.Done()
	result := translateResult{ID: id}
	detail := fetchBoardDetail(e.ctx, e.dispatcher, e.scope, id)
	if detail.ShowCode != "" {
		result.Result = boardHumanizeResult{Code: detail.ShowCode}
	} else {
		result.Result = e.translator(e.ctx, id, detail.Title, detail.Body)
	}
	if e.ctx.Err() == nil {
		e.deliver(tuiMessage{Kind: msgBoardTranslateResult, Translate: result})
	}
}

func (e *tuiExecutor) worker() {
	defer e.wg.Done()
	for {
		select {
		case <-e.ctx.Done():
			return
		case job := <-e.jobs:
			switch {
			case job.Palette != nil:
				countTUIVerbUse(job.Palette.Verb)
				result := executePaletteRequest(e.ctx, e.dispatcher, e.scope, *job.Palette)
				e.deliver(tuiMessage{Kind: msgPaletteResult, PaletteResult: result.Text, PaletteDetails: result.Details, PaletteOutcome: result.Outcome, PaletteData: result.Data})
			case job.Search != "":
				countTUIVerbUse("grep")
				e.deliver(tuiMessage{Kind: msgBoardSearchResult, BoardSearch: fetchBoardSearch(e.ctx, e.dispatcher, e.scope, job.Search)})
			case job.Get != "":
				e.deliver(tuiMessage{Kind: msgBoardGetResult, BoardGet: fetchBoardGet(e.ctx, e.dispatcher, e.scope, job.Get)})
			case job.DetailID != "":
				result := detailResult{View: job.View, Generation: job.Generation, ID: job.DetailID}
				switch job.View {
				case viewBoard:
					result.Board = fetchBoardDetail(e.ctx, e.dispatcher, e.scope, job.DetailID)
				case viewTickets:
					result.Detail = fetchTicketDetail(e.ctx, e.dispatcher, e.scope, job.DetailID)
				case viewFindings:
					result.Detail = fetchFindingDetail(e.ctx, e.dispatcher, e.scope, job.DetailID)
				}
				e.deliver(tuiMessage{Kind: msgDetailResult, Detail: result})
			default:
				e.deliver(tuiMessage{Kind: msgFetchResult, Fetch: fetchTUIView(e.ctx, e.dispatcher, e.scope, job.View, job.Generation)})
			}
		}
	}
}

func (e *tuiExecutor) deliver(message tuiMessage) {
	select {
	case e.messages <- message:
	case <-e.ctx.Done():
	}
}

func runTUIWatchLoop(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, messages chan<- tuiMessage, reconnect <-chan struct{}) {
	request := core.Request{Verb: "watch", Args: map[string]any{"from_now": true, "wait_ms": int64(20_000)}}
	fail := func(code string) bool {
		return sendTUIMessage(ctx, messages, tuiMessage{Kind: msgWatchError, Code: code}) &&
			sendTUIMessage(ctx, messages, tuiMessage{Kind: msgEOF}) &&
			waitTUIReconnect(ctx, reconnect)
	}
	for {
		if ctx.Err() != nil {
			return
		}
		exchangeCtx, cancel := context.WithTimeout(ctx, watchExchangeTimeout)
		response := dispatcher.Dispatch(exchangeCtx, scope, request)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if !response.OK {
			if !fail(response.Code) {
				return
			}
			continue
		}
		batch, err := decodeWatchResponse(response)
		if err != nil {
			if !fail(tuiDecodeError) {
				return
			}
			continue
		}
		if !sendTUIMessage(ctx, messages, tuiMessage{Kind: msgWatchBatch, Events: batch.Events, Cursor: batch.Cursor}) {
			return
		}
		request.Args["from_now"] = false
		request.Args["from"] = strconv.FormatInt(batch.Cursor, 10)
		if batch.EOF && (!sendTUIMessage(ctx, messages, tuiMessage{Kind: msgEOF}) || !waitTUIReconnect(ctx, reconnect)) {
			return
		}
	}
}

func sendTUIMessage(ctx context.Context, messages chan<- tuiMessage, message tuiMessage) bool {
	select {
	case messages <- message:
		return true
	case <-ctx.Done():
		return false
	}
}

func waitTUIReconnect(ctx context.Context, reconnect <-chan struct{}) bool {
	select {
	case <-reconnect:
		return true
	case <-ctx.Done():
		return false
	}
}

func executePaletteRequest(ctx context.Context, dispatcher Dispatcher, scope daemon.WorktreeScope, request core.Request) paletteResult {
	if outcomeDispatcher, ok := dispatcher.(paletteOutcomeDispatcher); ok {
		return classifyPaletteDispatch(outcomeDispatcher.DispatchPalette(ctx, scope, request))
	}
	return classifyPaletteDispatch(paletteDispatchAttempt{
		Response: dispatcher.Dispatch(ctx, scope, request), Send: paletteSendMayHaveBeenSent, Evidenceless: true,
	})
}

func classifyPaletteDispatch(attempt paletteDispatchAttempt) paletteResult {
	if attempt.Err != nil {
		if attempt.Send == paletteSendNotSent {
			return paletteResult{Outcome: paletteRejected, Text: fmt.Sprintf("REJECTED (not sent)\n%s", attempt.Err)}
		}
		return paletteResult{Outcome: paletteOutcomeUnknown, Text: fmt.Sprintf("UNEVALUATED — outcome unknown\n%s", attempt.Err)}
	}
	if attempt.Malformed {
		return paletteResult{Outcome: paletteOutcomeUnknown, Text: "UNEVALUATED — outcome unknown\nmalformed daemon response"}
	}
	response := attempt.Response
	data, ok := paletteResponseData(response)
	if !response.OK {
		if !attempt.Evidenceless && response.Code != "" && response.Code != "OK" {
			if response.Code == runner.CodeConfineKillUnconfirmed {
				return unconfirmedResult(response, data)
			}
			return rejectedResult(response, data)
		}
		return paletteResult{Outcome: paletteOutcomeUnknown, Text: "UNEVALUATED — outcome unknown\nmissing terminal daemon response"}
	}
	if _, verdict := verdictMeaning[response.Code]; response.Code != "OK" && !verdict {
		return paletteResult{Outcome: paletteOutcomeUnknown, Text: "UNEVALUATED — outcome unknown\nmalformed daemon response"}
	}
	if !ok {
		return paletteResult{Outcome: paletteOutcomeUnknown, Text: "UNEVALUATED — outcome unknown\nmalformed daemon response data"}
	}
	return appliedResult(response, data)
}

func paletteResponseData(response core.Response) (json.RawMessage, bool) {
	data := response.RawData
	if len(data) == 0 && response.Data != nil {
		var err error
		data, err = json.Marshal(response.Data)
		if err != nil {
			return nil, false
		}
	}
	if len(data) > 0 && !json.Valid(data) {
		return nil, false
	}
	return data, true
}
