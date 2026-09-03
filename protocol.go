package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/arandu-io/framework/security"
)

// The wire format: JSON-RPC 2.0, which is what the protocol carries.
//
// It is in one file because both transports speak it and neither should have an
// opinion about it. stdio frames it with newlines and HTTP frames it with a
// request body, and everything between the frame and the Server is here.

// rpcRequest is one message, already taken apart. It carries no field tags
// because nothing decodes into it: parse reads the members by name.
type rpcRequest struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Params  json.RawMessage
}

// The id is not omitted when it is empty, unlike the request's. A client keys
// the calls it is waiting on by id, and an answer without one is an answer it
// has nowhere to put: the protocol asks for the member to be there and null when
// the request's could not be read, and a nil RawMessage encodes as exactly that.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// The codes this server sends about a message.
//
// The first three are about the message itself. The rest are about a call that
// was read and did not happen, and they exist because a tool fails in a place
// the others do not: a tool answers the model with a Response carrying IsError,
// which the model reads and can act on, while a resource is a document and a
// prompt is a conversation. A document whose text is the words of a failure is
// one the client caches, labels and hands to the model as the thing it asked
// for, and a conversation with no turns in it is one the model reads as there
// being nothing to say.
//
// codeInternal is also spelt out in bytes inside encode, because that one is
// the answer to marshalling itself having failed and nothing there can be
// trusted to encode.
const (
	codeParse            = -32700
	codeInvalidRequest   = -32600
	codeInvalidParams    = -32602
	codeMethodNotFound   = -32601
	codeInternal         = -32603
	codeResourceNotFound = -32002
)

// content is one piece of a result, in the shape the protocol carries.
type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// parse takes a message apart, and reports whether it was a JSON object at all.
//
// The members are read by name from a map rather than decoded into the struct,
// and the difference is case: encoding/json fills a field from a member whose
// name differs only in case, and the protocol's names do not differ only in
// case. A server that reads "METHOD" as "method" answers messages that nothing
// else along the path recognises as calls -- which is how the thing in front of
// it records one call and the thing behind it runs another. Reading by name also
// tells a member that is absent from one that is null, and that difference is
// the whole of what makes a message a notification.
func parse(body []byte) (rpcRequest, bool) {
	fields := members(body)
	if fields == nil {
		return rpcRequest{}, false
	}

	return rpcRequest{
		JSONRPC: text(fields, "jsonrpc"),
		ID:      fields["id"],
		Method:  text(fields, "method"),
		Params:  fields["params"],
	}, true
}

// members reads a JSON object, and answers nil for anything that is not one.
func members(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	return fields
}

// text reads one member as a string. A member that is absent, null or of any
// other type reads as empty, which every caller here treats as absent.
func text(fields map[string]json.RawMessage, name string) string {
	var s string
	_ = json.Unmarshal(fields[name], &s)
	return s
}

// isID reports whether a member can serve as a request id, which this revision
// of the protocol allows to be a string or an integer and nothing else.
//
// Null is refused, and it is the one worth stating: base JSON-RPC allows it and
// this revision removes it. A client that sends null is not sending a
// notification -- it is waiting for an answer, and it named the call nothing to
// key that answer on. Answering it as though it were an ordinary request hands
// back something that matches no call, and reading it as a notification leaves
// the client waiting until it gives up.
//
// An absent member is allowed and is not a bad id: a message without one is a
// notification, which is a different thing from a request that named an id this
// server cannot carry.
// The shape decides which of the two it is before anything decodes it, and
// that order is not a style: decoding null into a string succeeds and leaves
// the string empty, so a check that asked "does this read as a string" would
// answer yes about the one value being refused.
func isID(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 {
		return true
	}
	if value[0] == '"' {
		var s string
		return json.Unmarshal(value, &s) == nil
	}
	return isInteger(value)
}

// isInteger reports whether a member is a JSON number written as an integer.
//
// The digits are read rather than the value, because an id larger than any
// number this program holds is still an id: it is echoed back byte for byte and
// nothing here ever counts with it. Reading it into a float would refuse a
// well-formed message over the one member that was fine, and reading it into an
// int64 would refuse it a little later.
//
// Reading the digits is also what refuses the fraction and the exponent forms.
// Both are numbers and neither is an integer, and there is no integer this
// server could echo for one that is the id that was sent.
func isInteger(raw json.RawMessage) bool {
	digits := bytes.TrimPrefix(bytes.TrimSpace(raw), []byte("-"))
	if len(digits) == 0 {
		return false
	}
	for _, b := range digits {
		if b < '0' || b > '9' {
			return false
		}
	}
	return true
}

// isNotification reports whether a method name belongs to a message the sender
// is not waiting for an answer to.
//
// The protocol names every notification it defines under one prefix and no
// request under it, so the prefix is the test. A list of the nine would be a
// second place to add the tenth to, and the copy that was not updated is a
// server that answers a message nobody is listening for.
func isNotification(method string) bool {
	return strings.HasPrefix(method, "notifications/")
}

// paramsShape is what a message's params member turned out to be. It decides
// whether the parameters can be read at all, which is a question about the
// message rather than about the method it names.
type paramsShape int

const (
	// paramsNone is an absent member or a null one. The protocol allows the
	// member to be left out, and null is how a client whose encoder always
	// writes it says the same thing: this call has no parameters. Nothing is
	// dropped by reading the two the same way.
	paramsNone paramsShape = iota

	// paramsByName is a JSON object, which is the one shape this protocol's
	// methods take: every one of them names its parameters.
	paramsByName

	// paramsByPosition is a JSON array. JSON-RPC carries parameters that way as
	// well, so a client sending one is not malformed by that standard -- but
	// nothing here declares an order to read them in, so there is no way to
	// answer the call rather than guess at it.
	paramsByPosition

	// paramsMalformed is a number, a string or a boolean: not a structure, which
	// is what the member is required to be whenever it is there.
	paramsMalformed
)

// shapeOfParams reads the params member without decoding it.
//
// The shape is what decides the answer, and decoding would have to succeed
// before the shape could be told -- which is the order that makes a number where
// an object belongs arrive at a method as no parameters at all.
func shapeOfParams(raw json.RawMessage) paramsShape {
	value := bytes.TrimSpace(raw)
	switch {
	case len(value) == 0 || string(value) == "null":
		return paramsNone
	case value[0] == '{':
		return paramsByName
	case value[0] == '[':
		return paramsByPosition
	default:
		return paramsMalformed
	}
}

// argumentsOf reads the arguments member of a call, and reports whether it
// could be read at all.
//
// It asks of arguments what shapeOfParams asks of params, and for the same
// reason one level further in: a member that is not an object has no arguments
// to read, so decoding it into nothing and going on runs the call as though none
// had been sent. That is worse here than it is for params, because nothing
// downstream notices -- a tool whose arguments are all optional passes its own
// schema and runs, and the client receives a result for a message this server
// could not read.
//
// An absent member and a null one both mean the call carries no arguments, which
// is a call the schema is free to accept.
func argumentsOf(fields map[string]json.RawMessage) (map[string]any, bool) {
	raw := fields["arguments"]
	if shapeOfParams(raw) == paramsNone {
		return map[string]any{}, true
	}

	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, false
	}
	return args, true
}

// failure builds an answer that carries no result, for the given id or for none.
func failure(id json.RawMessage, code int, message string) []byte {
	return encode(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{code, message}})
}

// tooLong is the answer to a message longer than a transport reads.
//
// It names no id because the id is somewhere inside the part that was refused,
// and reading far enough to find it is the thing being refused.
func tooLong() []byte {
	return failure(nil, codeInvalidRequest, "the message is longer than this server reads")
}

// lifecycle is where one connection stands in the handshake.
//
// It belongs to a connection rather than to the Server, and that is the whole
// of the design: a Server answers every client that reaches it, so a flag on it
// would let the first client's initialize open the session of the second. Local
// holds one for the life of the stream it is serving. The HTTP transport passes
// none, because a request there is one message with no connection behind it --
// what state it could keep is a session, and this transport has none to keep it
// in.
type lifecycle struct{ initialized bool }

// admit reports whether a message may be acted on in this state, and what to
// say when it may not.
//
// ping and the notifications are admitted throughout: a ping is how a client
// finds out whether anything is there at all, and nobody is waiting for the
// answer to a notification.
func (l *lifecycle) admit(method string) (string, bool) {
	switch {
	case method == "initialize":
		if l.initialized {
			// The two ends disagree about everything that came between: to the
			// client the session begins now, and to this server it began
			// earlier and has answers outstanding.
			return "this connection is already initialized", false
		}
	case method == "ping", isNotification(method):
	case !l.initialized:
		return "this connection is not initialized: send initialize first", false
	}
	return "", true
}

// Handle answers one JSON-RPC message.
//
// It returns nil for a notification -- a message with no id, which the protocol
// says gets no answer. Sending one anyway is what makes a client hang up.
//
// The handshake is not enforced here, because a caller holding a Server has no
// connection: the state belongs to one, and the transport that has a connection
// is the one that keeps it.
func (s *Server) Handle(ctx context.Context, subject security.Subject, body []byte) []byte {
	return s.handle(ctx, subject, body, nil)
}

// handle answers one message, in the state the connection is in. A nil state is
// a caller with no connection, and nothing about the handshake is asked of it.
func (s *Server) handle(ctx context.Context, subject security.Subject, body []byte, state *lifecycle) []byte {
	req, ok := parse(body)
	if !ok {
		// Bytes that are not JSON and JSON that is not an object are different
		// mistakes, and which one it was decides where the person reading the
		// answer looks: at the encoder, or at what it put in the message.
		if json.Valid(body) {
			return failure(nil, codeInvalidRequest, "the message is JSON but not a request")
		}
		return failure(nil, codeParse, "the message is not JSON")
	}
	if !isID(req.ID) {
		// Before anything else reads it, because every answer below is built
		// around this member and one that cannot be carried has to be refused
		// while there is still an answer to refuse it with.
		//
		// The id is what a client matches an answer to a call by, so echoing a
		// shape the protocol does not carry hands it back something its own
		// matching has nowhere to key on. The answer names no id, which is what
		// the protocol asks for when the request's could not be read.
		return failure(nil, codeInvalidRequest, "the id must be a string or an integer")
	}
	if req.JSONRPC != "2.0" {
		return failure(req.ID, codeInvalidRequest, "this server speaks JSON-RPC 2.0")
	}
	if req.Method == "" {
		// A message with no method is not a request at all, and the usual one is
		// an answer that arrived where a call was expected. Saying so beats
		// reporting that a method named by the empty string is not implemented.
		return failure(req.ID, codeInvalidRequest, "the message names no method")
	}
	if isNotification(req.Method) && len(req.ID) != 0 {
		// A notification carries no id -- that is what makes it one -- so a
		// message that names a notification and carries an id is neither: not a
		// notification, because of the id, and not a request, because no method
		// under that prefix answers one.
		//
		// It is refused rather than answered because answering is the failure
		// that stays invisible until it is not: a client that was never waiting
		// receives an answer, and what it does with one it cannot match to a
		// call is its own decision -- the strict ones close the connection.
		return failure(req.ID, codeInvalidRequest,
			req.Method+" is a notification, and a notification carries no id")
	}

	answer := func(result any) []byte {
		if len(req.ID) == 0 {
			return nil // a notification
		}
		return encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
	}

	// refuse reports a message that will not be acted on -- and reports nothing
	// at all when it was a notification, which is answered by silence however
	// wrong it was. The sender declared it is not listening, so the only thing
	// left to do about its mistake is to not perform it.
	refuse := func(code int, message string) []byte {
		if len(req.ID) == 0 {
			return nil
		}
		return failure(req.ID, code, message)
	}

	// Before the method reads them, because a method reads the members it knows
	// by name and a params that is not an object has no members to read: it
	// reaches every branch below as though the call had arrived with nothing in
	// it. What the client then gets back is a complaint about the parameter that
	// went missing rather than about the parameters it did send, which points
	// whoever is reading at the one part of the message that was fine.
	if state != nil {
		// Before the parameters, because a message the connection is in no
		// state to act on will not be acted on however well formed it is.
		if problem, ok := state.admit(req.Method); !ok {
			return refuse(codeInvalidRequest, problem)
		}
	}

	switch shapeOfParams(req.Params) {
	case paramsNone, paramsByName:
	case paramsByPosition:
		return refuse(codeInvalidParams,
			"params must be an object: every method here names its parameters, and there is no order to read them in")
	default:
		return refuse(codeInvalidParams, "params must be an object")
	}

	switch req.Method {
	case "initialize":
		if problem := initializeProblem(req.Params); problem != "" {
			return refuse(codeInvalidParams, problem)
		}
		if state != nil && len(req.ID) != 0 {
			// On the answer, not on the message: the handshake is complete when
			// the client has been told what it is speaking to, and a message
			// nobody was waiting for received none.
			state.initialized = true
		}
		return answer(map[string]any{
			// The one revision this server speaks, whatever was asked for. A
			// server that echoes the client's version has agreed to a revision
			// it cannot hold up, and the disagreement then surfaces as a member
			// that is missing rather than as a version that was refused.
			"protocolVersion": Version,
			"serverInfo":      map[string]any{"name": s.Name, "version": s.Version},
			"instructions":    s.Instructions,
			// Only what this server has. Declaring a capability it cannot serve
			// is how a client asks once and gets an error it reports as the
			// server being broken.
			"capabilities": s.capabilities(),
		})

	case "ping":
		return answer(map[string]any{})

	case "notifications/initialized":
		// Reached without an id, because one that carried it was refused above.
		// There is nothing to do and nothing to answer.
		return nil

	case "tools/list":
		tools := make([]map[string]any, 0, len(s.Tools))
		for _, t := range s.Tools {
			tools = append(tools, map[string]any{
				"name":        t.Name(),
				"description": t.Description(),
				"inputSchema": t.Schema().JSON(),
			})
		}
		return answer(map[string]any{"tools": tools})

	case "tools/call":
		p := members(req.Params)
		arguments, ok := argumentsOf(p)
		if !ok {
			return refuse(codeInvalidParams, "arguments must be an object")
		}

		out := s.Call(ctx, subject, text(p, "name"), arguments)
		return answer(map[string]any{
			"content": []content{{Type: "text", Text: out.Text}},
			"isError": out.IsError,
		})

	case "resources/list":
		list := make([]map[string]any, 0, len(s.Resources))
		for _, r := range s.Resources {
			list = append(list, map[string]any{
				"uri": r.URI(), "name": r.Name(),
				"description": r.Description(), "mimeType": mimeOr(r.MimeType()),
			})
		}
		return answer(map[string]any{"resources": list})

	case "resources/read":
		uri := text(members(req.Params), "uri")

		// The type the resource declares, read through the same default the
		// listing uses. Naming one type in resources/list and another here
		// describes one resource two ways, and a client that took the listing
		// at its word gets bytes it was told to expect something else from.
		//
		// The same pass answers whether there is a resource at all, which is a
		// different failure from a read that broke: the client that named the
		// wrong URI can correct it, and the one whose read failed can retry.
		mime, known := "text/plain", false
		for _, r := range s.Resources {
			if r.URI() == uri {
				mime, known = mimeOr(r.MimeType()), true
				break
			}
		}
		if !known {
			return refuse(codeResourceNotFound, "there is no resource at "+uri)
		}

		out := s.Read(ctx, subject, uri)
		if out.IsError {
			// A read that did not happen is a failure of the call and not a
			// document. Putting its text in contents describes the failure as
			// the resource, and everything downstream then treats it as one --
			// the client caches it under the URI, and the model reads "not
			// allowed" as the thing it asked for.
			return refuse(codeInternal, out.Text)
		}
		return answer(map[string]any{
			"contents": []map[string]any{{"uri": uri, "mimeType": mime, "text": out.Text}},
		})

	case "prompts/list":
		list := make([]map[string]any, 0, len(s.Prompts))
		for _, pr := range s.Prompts {
			args := make([]map[string]any, 0, len(pr.Arguments()))
			for _, a := range pr.Arguments() {
				args = append(args, map[string]any{
					"name": a.Name, "description": a.Description, "required": a.Required,
				})
			}
			list = append(list, map[string]any{
				"name": pr.Name(), "description": pr.Description(), "arguments": args,
			})
		}
		return answer(map[string]any{"prompts": list})

	case "prompts/get":
		p := members(req.Params)
		arguments, ok := argumentsOf(p)
		if !ok {
			return refuse(codeInvalidParams, "arguments must be an object")
		}
		name := text(p, "name")

		for _, pr := range s.Prompts {
			if pr.Name() != name {
				continue
			}
			if problem := checkArguments(pr.Arguments(), arguments); problem != nil {
				// Before Render, for the reason the tool schema runs before
				// Handle: the messages it builds are what a model acts on next,
				// so a conversation started from an argument nobody sent is
				// started about the wrong thing -- and it arrives looking like
				// a result, because it is one.
				return refuse(codeInvalidParams, name+": "+problem.Error())
			}

			messages, err := pr.Render(ctx, Request{Arguments: arguments, subject: subject})
			if err != nil {
				// A conversation that was not built is a failure of the call.
				// Carried as a result with no messages it is indistinguishable
				// from a prompt that had nothing to say, so a refusal reads as
				// an empty conversation -- which is the answer this server
				// refuses to give for a tool, given for a prompt instead.
				return refuse(codeInternal, err.Error())
			}
			out := make([]map[string]any, 0, len(messages))
			for _, m := range messages {
				out = append(out, map[string]any{
					"role": m.Role, "content": content{Type: "text", Text: m.Text},
				})
			}
			return answer(map[string]any{"description": pr.Description(), "messages": out})
		}
		// The name is what the client sent, so it is the one thing it can
		// correct. An empty conversation names nothing to correct: the model
		// reads a prompt that exists and is empty, and asks again.
		return refuse(codeInvalidParams, "there is no prompt called "+name)

	default:
		if len(req.ID) == 0 {
			return nil
		}
		return failure(req.ID, codeMethodNotFound, "this server does not implement "+req.Method)
	}
}

// initializeProblem reports what is wrong with the parameters of a handshake,
// or the empty string if nothing is.
//
// initialize is the one message whose parameters decide how the rest of the
// session is read, and a handshake answered without them leaves the client
// holding a session it believes was negotiated. Nothing reports that: the
// disagreement surfaces later, at the first message that depends on the
// agreement, which is a long way from the message that was wrong.
//
// The two structures are checked for being structures and no further. What a
// client declares inside them is the client's to declare, and refusing a member
// this revision does not name would refuse the revision after it.
func initializeProblem(params json.RawMessage) string {
	fields := members(params)
	if fields == nil {
		return "initialize takes parameters: the revision being spoken is named there"
	}
	if version := text(fields, "protocolVersion"); version == "" {
		return "initialize must name the protocolVersion being asked for, as a string"
	}
	for _, name := range []string{"capabilities", "clientInfo"} {
		if raw, present := fields[name]; present && shapeOfParams(raw) != paramsByName {
			return name + " must be an object"
		}
	}
	return ""
}

// capabilities is what this server actually has.
func (s *Server) capabilities() map[string]any {
	out := map[string]any{}
	if len(s.Tools) > 0 {
		out["tools"] = map[string]any{}
	}
	if len(s.Resources) > 0 {
		out["resources"] = map[string]any{}
	}
	if len(s.Prompts) > 0 {
		out["prompts"] = map[string]any{}
	}
	return out
}

func mimeOr(m string) string {
	if m == "" {
		return "text/plain"
	}
	return m
}

func encode(r rpcResponse) []byte {
	body, err := json.Marshal(r)
	if err != nil {
		// Marshalling a response of our own shape cannot fail for a reason the
		// caller can act on, and returning nothing would hang the client.
		return []byte(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"encoding the answer failed"}}`)
	}
	return body
}
