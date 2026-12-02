package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// failPending fails every in-flight control request and makes new ones fail
// immediately. It runs when the message loop ends, after which no control
// response can arrive. The error wraps ErrTransportClosed and, when known,
// the transport's own error.
func (q *Query) failPending() {
	var err error
	if cause := q.transport.GetError(); cause != nil {
		err = types.NewCLIConnectionErrorWithCause("control request aborted", errors.Join(types.ErrTransportClosed, cause))
	} else {
		err = types.NewCLIConnectionErrorWithCause("control request aborted", types.ErrTransportClosed)
	}

	q.mu.Lock()
	pending := q.requestMap
	q.requestMap = make(map[string]chan responseResult)
	q.requestsClosed = err
	q.mu.Unlock()

	for _, ch := range pending {
		ch <- responseResult{err: err} // buffered (cap 1), and removed from the map, so no other sender
	}
}

// handleControlResponse handles a control response message.
func (q *Query) handleControlResponse(msg *types.SystemMessage) error {
	// Parse response - use msg.Response for control_response messages
	responseData := msg.Response
	if responseData == nil {
		return types.NewControlProtocolError("invalid control response format: response field is nil")
	}

	requestID, ok := responseData["request_id"].(string)
	if !ok {
		return types.NewControlProtocolError("missing request_id in control response")
	}

	// Find pending request
	q.mu.Lock()
	responseChan, exists := q.requestMap[requestID]
	if exists {
		delete(q.requestMap, requestID)
	}
	q.mu.Unlock()

	if !exists {
		// Orphaned response - might be a timeout or duplicate
		return nil
	}

	// Check for error response
	subtype, _ := responseData["subtype"].(string)
	if subtype == "error" {
		errMsg, _ := responseData["error"].(string)
		if errMsg == "" {
			errMsg = "unknown control protocol error"
		}
		responseChan <- responseResult{err: types.NewControlProtocolError(errMsg)} // buffered, single sender
		return nil
	}

	// Success response
	response, _ := responseData["response"].(map[string]any)
	responseChan <- responseResult{response: response} // buffered, single sender
	return nil
}

// sendControlRequest sends a control request to CLI and waits for response.
// request is the body: a map or a struct with JSON tags.
func (q *Query) sendControlRequest(ctx context.Context, request any) (map[string]any, error) {
	if !q.isStreamingMode {
		return nil, types.NewControlProtocolError("control requests require streaming mode")
	}

	// Generate unique request ID
	requestID := q.generateRequestID()

	// Create response channel
	responseChan := make(chan responseResult, 1)
	q.mu.Lock()
	if q.requestsClosed != nil {
		err := q.requestsClosed
		q.mu.Unlock()
		return nil, err
	}
	q.requestMap[requestID] = responseChan
	q.mu.Unlock()

	// Build control request
	controlRequest := map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    request,
	}

	// Marshal and send
	data, err := json.Marshal(controlRequest)
	if err != nil {
		q.mu.Lock()
		delete(q.requestMap, requestID)
		q.mu.Unlock()
		return nil, types.NewControlProtocolErrorWithCause("failed to marshal control request", err)
	}

	if err := q.transport.Write(ctx, string(data)); err != nil {
		q.mu.Lock()
		delete(q.requestMap, requestID)
		q.mu.Unlock()
		return nil, types.NewControlProtocolErrorWithCause("failed to send control request", err)
	}

	// Wait for response with timeout
	select {
	case result := <-responseChan:
		if result.err != nil {
			return nil, result.err
		}
		return result.response, nil
	case <-ctx.Done():
		q.mu.Lock()
		delete(q.requestMap, requestID)
		q.mu.Unlock()
		return nil, ctx.Err()
	}
}

// sendSuccessResponse sends a success control response.
func (q *Query) sendSuccessResponse(requestID string, response map[string]any) {
	controlResponse := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   response,
		},
	}

	data, err := json.Marshal(controlResponse)
	if err != nil {
		q.logger.Error("sendSuccessResponse: failed to marshal response: %v", err)
		return
	}

	if err := q.transport.Write(q.ctx, string(data)); err != nil {
		q.logger.Error("sendSuccessResponse: failed to write: %v", err)
	}
}

// sendErrorResponse sends an error control response.
func (q *Query) sendErrorResponse(requestID string, errorMsg string) {
	controlResponse := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": requestID,
			"error":      errorMsg,
		},
	}

	data, err := json.Marshal(controlResponse)
	if err != nil {
		q.logger.Error("sendErrorResponse: failed to marshal response: %v", err)
		return
	}

	if err := q.transport.Write(q.ctx, string(data)); err != nil {
		q.logger.Error("sendErrorResponse: failed to write: %v", err)
	}
}

// generateRequestID generates a unique request ID.
func (q *Query) generateRequestID() string {
	id := atomic.AddInt64(&q.nextRequestID, 1)
	return fmt.Sprintf("req_%d", id)
}

// registerHookCallback registers a hook callback and returns its ID.
func (q *Query) registerHookCallback(callback types.HookCallbackFunc) string {
	q.mu.Lock()
	defer q.mu.Unlock()

	id := atomic.AddInt64(&q.nextHookCallbackID, 1)
	callbackID := fmt.Sprintf("hook_%d", id)
	q.hookCallbacks[callbackID] = callback
	return callbackID
}
