package commandbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/hecatehq/acp-adapter-kit/acp"
	v2 "github.com/hecatehq/acp-adapter-kit/acp/v2"
	adapterprocess "github.com/hecatehq/acp-adapter-kit/process"
	"github.com/hecatehq/acp-adapter-kit/runtimeacp"
)

// NewProtocolServer routes each connection to v1 or experimental v2. V1 keeps
// its own command bridge. V2 shares a manager across connections.
func NewProtocolServer(info acp.AdapterInfo, spec Spec) *acp.Server {
	bridge := New(spec)
	config := []v2.ConfigOption{}
	for _, option := range spec.Options {
		current, _ := json.Marshal(option.DefaultValue)
		choices := []v2.ConfigValue{}
		for _, choice := range option.Options {
			choices = append(choices, v2.ConfigValue{Value: choice.Value, Name: choice.Name, Description: choice.Description})
		}
		config = append(config, v2.ConfigOption{ConfigID: option.ID, Name: option.Name, Description: option.Description, Category: option.Category, Type: "select", CurrentValue: current, Options: choices})
	}
	manager, managerErr := v2.NewSessionManager(bridge.runV2Prompt, bridge.sessionOptionsV2(info, config))
	return acp.NewProtocolRouter(map[uint16]acp.ProtocolFactory{
		1: func() *acp.Server { return acp.NewServer(info, New(spec).Options()...) },
		2: func() *acp.Server {
			if managerErr != nil {
				return v2.NewImplementation(v2.Implementation{Name: info.Name, Version: info.Version}, func(v2.InitializeRequest) (v2.InitializeOptions, *acp.RPCError) {
					return v2.InitializeOptions{}, &acp.RPCError{Code: -32603, Message: "Invalid session configuration"}
				})
			}
			return manager.NewImplementation(v2.Implementation{Name: info.Name, Version: info.Version, Title: &info.Title})
		},
	})
}

func (b *Bridge) runV2Prompt(ctx context.Context, prompt v2.Prompt, turn *v2.Turn) (reason string, rpcErr *acp.RPCError) {
	if b.spec.BuildPrompt == nil {
		return "", &acp.RPCError{Code: -32603, Message: "Prompt execution is unavailable"}
	}
	params := runtimeacp.PromptParams{SessionID: prompt.SessionID}
	for _, raw := range prompt.Content {
		var block runtimeacp.ContentBlock
		if json.Unmarshal(raw, &block) != nil {
			return "", invalidParams("invalid prompt content", nil)
		}
		params.Prompt = append(params.Prompt, block)
	}
	b.mu.Lock()
	state := b.sessions[prompt.SessionID]
	if state == nil {
		nativeID := prompt.SessionID
		if b.spec.V2Bindings == nil {
			id, err := b.newID()
			if err != nil {
				b.mu.Unlock()
				return "", &acp.RPCError{Code: -32603, Message: "Native session ID generation failed"}
			}
			nativeID = id
			for _, existing := range b.sessions {
				if existing.ID == nativeID {
					b.mu.Unlock()
					return "", &acp.RPCError{Code: -32603, Message: "Native session ID is already in use"}
				}
			}
		}
		state = &sessionState{Session: Session{ID: nativeID, Adopted: prompt.Restored, CWD: prompt.Cwd, Config: defaultConfig(b.spec.Options)}}
		b.sessions[prompt.SessionID] = state
	}
	snapshot := *state
	snapshot.Session = cloneSession(state.Session)
	snapshot.transcript = cloneTranscript(state.transcript)
	b.mu.Unlock()
	// Keep credentials, instructions and roots confined to the invocation.
	snapshot.AdditionalDirectories = cloneStrings(prompt.Settings.AdditionalDirectories)
	if system := prompt.Settings.SystemPrompt; system != nil {
		snapshot.SystemPrompt, snapshot.SystemPromptMode = system.Text, system.Mode
	}
	for _, server := range prompt.Settings.MCPServers {
		raw, _ := json.Marshal(server)
		var converted runtimeacp.MCPServer
		_ = json.Unmarshal(raw, &converted)
		snapshot.MCPServers = append(snapshot.MCPServers, converted)
	}
	for _, option := range prompt.Settings.ConfigOptions {
		var value string
		if json.Unmarshal(option.CurrentValue, &value) == nil {
			snapshot.Config[option.ConfigID] = value
		}
	}
	prepared, stage, err := preparePromptResources(ctx, params, b.spec.PromptResourceLimits, b.spec.PromptResourceTempDir, b.promptResourceCleanupHook)
	if err != nil {
		return "", &acp.RPCError{Code: -32603, Message: "Prompt resource preparation failed"}
	}
	if stage != nil {
		defer func() {
			if stage.cleanup() != nil {
				reason = ""
				rpcErr = &acp.RPCError{Code: -32603, Message: "Prompt resource cleanup failed"}
			}
		}()
	}
	stageDir := ""
	if stage != nil {
		stageDir = stage.dir
		snapshot.AdditionalDirectories = append(snapshot.AdditionalDirectories, stage.dir)
		if err := stage.verify(); err != nil {
			return "", &acp.RPCError{Code: -32603, Message: "Prompt resource verification failed"}
		}
	}
	redactor := newPromptResourceRedactor(prepared, stageDir)
	prepared = b.promptParamsForSession(&snapshot, prepared)
	command, err := b.spec.BuildPrompt(snapshot.Session, prepared)
	if err != nil {
		return "", invalidParams("invalid provider prompt configuration", nil)
	}
	if stage != nil {
		if err := stage.verify(); err != nil {
			return "", &acp.RPCError{Code: -32603, Message: "Prompt resource verification failed"}
		}
	}
	if ctx.Err() != nil {
		return "", nil
	}
	parentCtx := ctx
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer func() {
		if parentCtx.Err() == nil && ctx.Err() != nil && rpcErr == nil {
			reason = "cancelled"
		}
	}()
	terminalID := prompt.MessageID + "/terminal"
	if err := turn.StartTerminal(terminalID, "Run agent", command.Dir, stop); err != nil {
		return "", &acp.RPCError{Code: -32603, Message: "Terminal announcement failed"}
	}
	var terminalCode *int64
	defer func() { _ = turn.ExitTerminal(terminalID, terminalCode, nil) }()
	wrapper := prompt.MessageID + "/command"
	if err := turn.CancellableTool(v2.ToolCallUpdate{ToolCallID: wrapper, Title: sdk.PatchSet("Run agent"), Kind: sdk.PatchSet("execute"), Status: sdk.PatchSet("in_progress"), Content: sdk.PatchSet([]json.RawMessage{json.RawMessage(fmt.Sprintf(`{"type":"terminal","terminalId":%q}`, terminalID))})}, stop); err != nil {
		return "", &acp.RPCError{Code: -32603, Message: "Tool update failed"}
	}
	parser := b.newStreamParser(snapshot.Session, prepared)
	var transcript strings.Builder
	streamRedactor := redactor.Stream()
	emit := func(events []StreamEvent) error {
		safe := redactPromptStreamEvents(events, redactor.RedactFinal)
		if err := emitV2StreamEvents(ctx, turn, prompt.MessageID, safe); err != nil {
			return err
		}
		for _, event := range safe {
			u := event.Update
			var text string
			if u["sessionUpdate"] == "agent_message_chunk" {
				content, _ := u["content"].(map[string]any)
				text, _ = content["text"].(string)
			} else if value, ok := u["rawOutput"]; ok {
				text = stringifyStreamValue(value) + "\n"
			}
			if text != "" {
				if err := turn.TerminalOutput(terminalID, []byte(text)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	onChunk := func(chunk []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if parser != nil {
			events, err := parser.Parse(chunk)
			if err != nil {
				return err
			}
			return emit(events)
		}
		transcript.Write(chunk)
		text := streamRedactor.Push(string(chunk))
		if text != "" {
			if err := turn.TerminalOutput(terminalID, []byte(text)); err != nil {
				return err
			}
			return turn.Text(text)
		}
		return nil
	}
	var result adapterprocess.Result
	if runner, ok := b.spec.Runner.(StreamRunner); ok {
		result, err = runner.RunStream(ctx, command, onChunk)
	} else {
		result, err = b.spec.Runner.Run(ctx, command)
		if ctx.Err() == nil && err == nil {
			err = onChunk(result.Stdout)
		}
	}
	if err == nil {
		code := int64(0)
		terminalCode = &code
	} else {
		var exitErr *adapterprocess.ExitError
		if errors.As(err, &exitErr) {
			code := int64(exitErr.Code)
			terminalCode = &code
		}
	}
	if ctx.Err() != nil {
		return "", nil
	}
	if parser != nil && err == nil {
		events, flushErr := parser.Flush()
		if flushErr != nil {
			err = flushErr
		} else {
			err = emit(events)
		}
		transcript.WriteString(parser.Transcript())
	} else if parser == nil && err == nil {
		if text := streamRedactor.Flush(); text != "" {
			if outputErr := turn.TerminalOutput(terminalID, []byte(text)); outputErr != nil {
				err = outputErr
			} else {
				err = turn.Text(text)
			}
		}
	}
	if ctx.Err() != nil {
		return "", nil
	}
	if err != nil {
		if b.authRequired(result, err) {
			return "", authRequired(nil)
		}
		// V2 has already acknowledged insertion. Report the classification for
		// diagnostics only, without retrying or retaining raw process output.
		failure := &acp.RPCError{Code: -32603, Message: "Prompt command failed"}
		if kind := b.classifyPromptFailure(snapshot.Session, command, result, err); kind != "" {
			failure.Data = map[string]string{"errorKind": kind}
		}
		return "", failure
	}
	if stage != nil {
		if err := stage.cleanup(); err != nil {
			return "", &acp.RPCError{Code: -32603, Message: "Prompt resource cleanup failed"}
		}
	}
	if err := turn.ToolCall(v2.ToolCallUpdate{ToolCallID: wrapper, Status: sdk.PatchSet("completed")}); err != nil {
		return "", &acp.RPCError{Code: -32603, Message: "Tool completion failed"}
	}
	b.mu.Lock()
	if ctx.Err() == nil {
		state.PromptCount++
		if b.spec.IncludeTranscript {
			state.transcript = append(state.transcript, transcriptExchange{User: promptTranscriptText(params), Assistant: redactor.RedactFinal(transcript.String())})
			if max := b.maxTranscriptExchanges(); len(state.transcript) > max {
				state.transcript = append([]transcriptExchange(nil), state.transcript[len(state.transcript)-max:]...)
			}
		}
	}
	b.mu.Unlock()
	if parser != nil {
		return string(parser.StopReason()), nil
	}
	return "", nil
}

func emitV2StreamEvents(ctx context.Context, turn *v2.Turn, prefix string, events []StreamEvent) error {
	for _, event := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if req := event.PermissionRequest; req != nil {
			if err := turn.EndMessage(); err != nil {
				return err
			}
			raw, err := json.Marshal(req.RawInput)
			if err != nil {
				return err
			}
			call := v2.ToolCallUpdate{ToolCallID: prefix + "/tool/" + req.ToolCallID, Title: sdk.PatchSet(req.Title), Kind: sdk.PatchSet(req.Kind), RawInput: sdk.PatchSet(json.RawMessage(raw))}
			options := []v2.PermissionOption{}
			for _, option := range normalizePermissionOptions(req.Options) {
				// Provider stream events do not define a remembered-decision
				// scope. Offer honest one-operation choices until they do.
				switch option.Kind {
				case "allow_always":
					option.Kind = "allow_once"
					option.Name = "Allow once"
				case "reject_always":
					option.Kind = "reject_once"
					option.Name = "Reject once"
				}
				options = append(options, v2.PermissionOption{OptionID: option.OptionID, Name: option.Name, Kind: option.Kind})
			}
			decision, err := turn.RequestPermissionContext(ctx, v2.PermissionRequest{Title: req.Title, ToolCall: &call, Options: options})
			if err != nil {
				return err
			}
			if !decision.Allowed {
				return errors.New("permission rejected")
			}
		}
		update := event.Update
		if len(update) == 0 {
			continue
		}
		switch update["sessionUpdate"] {
		case "agent_message_chunk":
			content, _ := update["content"].(map[string]any)
			text, _ := content["text"].(string)
			if err := turn.Text(text); err != nil {
				return err
			}
		case "agent_thought_chunk":
			content, _ := update["content"].(map[string]any)
			text, _ := content["text"].(string)
			key, _ := update["messageId"].(string)
			if text != "" {
				if err := turn.Thought(key, text); err != nil {
					return err
				}
			}
		case "usage_update":
			used, u := update["used"].(int)
			size, s := update["size"].(int)
			if u && s && used >= 0 && size >= 0 {
				if err := turn.Usage(uint64(used), uint64(size)); err != nil {
					return err
				}
			}
		case "plan":
			raw, err := json.Marshal(update["entries"])
			if err != nil {
				return err
			}
			var entries []v2.PlanEntry
			if err := json.Unmarshal(raw, &entries); err != nil {
				return err
			}
			if err := turn.Plan(prefix+"/plan", entries); err != nil {
				return err
			}
		case "tool_call", "tool_call_update":
			// Tool events separate assistant narration from the next answer. Keep
			// adjacent text chunks in the same message, even across parser batches.
			if err := turn.EndMessage(); err != nil {
				return err
			}
			wire := make(map[string]any, len(update))
			for k, v := range update {
				if k != "sessionUpdate" {
					wire[k] = v
				}
			}
			id, ok := wire["toolCallId"].(string)
			if !ok {
				return fmt.Errorf("tool update missing ID")
			}
			wire["toolCallId"] = prefix + "/tool/" + id
			if content, ok := wire["content"]; ok {
				projected, err := v2ToolContent(content)
				if err != nil {
					return err
				}
				wire["content"] = projected
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				return err
			}
			var call v2.ToolCallUpdate
			if err := json.Unmarshal(raw, &call); err != nil {
				return err
			}
			if err := turn.ToolCall(call); err != nil {
				return err
			}
		}
	}
	return nil
}

// v1 parser events are an internal provider seam, not v2 wire payloads.
func v2ToolContent(value any) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, errors.New("malformed tool content")
	}
	for i, item := range items {
		if string(item["type"]) != `"diff"` {
			continue
		}
		if item["changes"] != nil {
			continue
		}
		var path, newText string
		if json.Unmarshal(item["path"], &path) != nil || json.Unmarshal(item["newText"], &newText) != nil {
			return nil, errors.New("malformed legacy diff")
		}
		legacy, _ := json.Marshal(item)
		converted, _ := json.Marshal(map[string]any{"type": "diff", "changes": []any{map[string]string{"operation": "modify", "path": path}}, "_meta": map[string]any{"acp-adapter-kit/legacyDiff": json.RawMessage(legacy)}})
		_ = json.Unmarshal(converted, &items[i])
	}
	return items, nil
}
