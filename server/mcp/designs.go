package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/parallel-preview/parallelpreview/drafts"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
)

// designs.go — sandbox_draft, sandbox_design_final and sandbox_design_delete.
// sandbox_draft: the AI sends only JSON (each phone's screen is a piece of HTML in it); control validates it
// (boxes/designs.go) and renders the screens inside hand-drawn phone frames, and the image goes straight into
// the tool result so this conversation sees it immediately. It is saved as a design on the account (not tied
// to a box; id is optional and only links it to that box), which the person views on the app's design page and
// reports on by circling and talking.
// The result carries reviewId (= this version's id) and designId (the design): the adapter registers it the
// same way as a review hand-off, so the person's report wakes this conversation.
// sandbox_design_final: a design not yet final stays in the person's app under Ready for you, and leaves once
// final; both the person (one tap) and the AI (this tool) can change it.
// On hand-off control marks this piece of work's drafts final itself (boxes/designs_manage.go), without
// relying on the AI to remember the call.
// sandbox_design_delete: deletes a design the person doesn't want, using the same function as delete on the
// app's design page. Final means "decided, the AI builds it"; delete means "not wanted".

func (s *Server) drawDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args := req.GetArguments()
	id, _ := args["id"].(string)
	topic, _ := args["topic"].(string)
	note, _ := args["note"].(string)
	// spec is every field except id, topic and note (boards, css), passed as is to the renderer for validation
	spec := map[string]any{}
	for k, v := range args {
		if k != "id" && k != "topic" && k != "note" {
			spec[k] = v
		}
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return mcp.NewToolResultError("arguments: " + err.Error()), nil
	}
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	// The box is an optional link; if given it must belong to this account
	var b *boxes.Box
	if strings.TrimSpace(id) != "" {
		if b, _, err = s.ownedBox(ctx, id); err != nil {
			return toolError(err), nil
		}
	}
	d, rendered, err := s.svc.CreateDesign(ctx, p.TenantID, b, boxes.DesignInput{Topic: topic, Note: note, Spec: raw})
	if err != nil {
		return toolError(err), nil
	}
	payload := designPayload(b, d, rendered, s.svc.DesignPageURL(d.DesignID))
	// The person learns a design is waiting only from the AI's reply (tellThePerson in server.go); designs drawn
	// by staff accounts (Principal.Employee) are delivered by the hosting operator itself
	if !p.Employee {
		language := s.accountLanguage(ctx)
		route := replyRouteOf(ctx, req)
		payload["tellThePerson"] = tellThePersonDesign(s.svc.DesignPageURL(d.DesignID), boxes.HowItWorksURL(language), route)
		payload["next"] = tellThePersonNote + payload["next"].(string)
		// A connection with no adapter and no card display gets design feedback only on the AI's next tool call
		if route == replyWait {
			payload["next"] = payload["next"].(string) + " Over this connection their feedback reaches you as fromHuman on your next tool call, not by itself." + plainConnectionSetup
		}
	}
	res := s.withMessages(ctx, b, payload)
	res.Content = append(res.Content, designContents(rendered)...)
	return res, nil
}

// designPayload is the JSON of a sandbox_draft result. It carries no image URLs (a signed URL costs about
// 1,200 tokens each and the model has no use for it; clients fetch images from the design API): the image
// follows the JSON. boxId is present only when a box was given this time.
func designPayload(b *boxes.Box, d *boxes.Design, rendered *drafts.Rendered, appURL string) map[string]any {
	payload := map[string]any{
		"ok": true, "designId": d.DesignID, "reviewId": d.ID, "kind": d.Kind, "topic": d.Topic, "version": d.Version,
		"appUrl": appURL,
		"next": "The picture is below and on its page (appUrl), which opens without signing in: give the person that link, which they can also send to others, and tell them in one line what to look at. " +
			"Feedback from any of them returns here: call sandbox_draft again with the same topic and a note, or sandbox_design_final once they agree (sandbox_review does it by itself).",
	}
	if b != nil {
		payload["boxId"] = b.ID
	}
	if len(rendered.Warnings) > 0 {
		payload["warnings"] = rendered.Warnings
	}
	return payload
}

// designContents is the image that follows the JSON: a shrunk JPEG (design_image.go), or the original PNG if it
// can't be shrunk.
func designContents(rendered *drafts.Rendered) []mcp.Content {
	out := make([]mcp.Content, 0, len(rendered.Images))
	for _, img := range rendered.Images {
		if small, _, _, ok := modelImage(img.Data); ok {
			out = append(out, mcp.NewImageContent(base64.StdEncoding.EncodeToString(small), "image/jpeg"))
			continue
		}
		out = append(out, mcp.NewImageContent(base64.StdEncoding.EncodeToString(img.Data), "image/png"))
	}
	return out
}

func (s *Server) registerDesignTools(add func(mcp.Tool, server.ToolHandlerFunc)) {
	add(tool("sandbox_draft", draftDescription, schemaDraft, false), s.withFeedbackCard(s.drawDraft))
	add(tool("sandbox_design_final", designFinalDescription, schemaDesignFinal, false), s.designFinal)
	add(tool("sandbox_design_delete", designDeleteDescription, schemaDesignDelete, false), s.designDelete)
}

// designFinal changes a design's final state, always on its latest version.
func (s *Server) designFinal(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	designID := strings.TrimSpace(req.GetString("designId", ""))
	final, err := s.svc.SetDesignFinal(ctx, p.TenantID, designID, req.GetBool("final", true), 0)
	if err != nil {
		return toolError(err), nil
	}
	return jsonResult(map[string]any{"ok": true, "designId": designID, "final": final}), nil
}

// designDelete deletes a design, using the same function as delete on the app's design page
// (boxes.Service.DeleteDesign).
func (s *Server) designDelete(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, err := principalOf(ctx)
	if err != nil {
		return toolError(err), nil
	}
	designID := strings.TrimSpace(req.GetString("designId", ""))
	if err := s.svc.DeleteDesign(ctx, p.TenantID, designID); err != nil {
		return toolError(err), nil
	}
	return jsonResult(map[string]any{"ok": true, "designId": designID, "deleted": true}), nil
}

const designDeleteDescription = "Delete a design the person does not want, the same as Delete on the design's page in their app: every version, the feedback on it and its pictures. It leaves Ready for you and its link stops opening; it cannot be undone, and drawing the same topic again starts a new design from v1. " +
	"Deleting is for not wanted; sandbox_design_final is for decided (the AI builds from it), which also leaves Ready for you but keeps the design on its page and can be undone. sandbox_waiting lists the designs waiting for the person with their designId."

const schemaDesignDelete = `{"type":"object","required":["designId"],"properties":{` +
	`"designId":{"type":"string","description":"The design: the dsg_… designId from sandbox_draft or sandbox_waiting"}}}`

const designFinalDescription = "Mark a screen draft final once the person agrees with it, or undo that. A design that is not final stays under Ready for you in the person's app until they report on its latest version or three days pass without a new version (the next version you draw puts it back); a final one leaves it and stays reachable by its link and on its box's page. " +
	"It is for when the person agrees with the draft. Handing over a build does it by itself: sandbox_review marks the drafts of this conversation or of the same box final and shows them on that box's page. " +
	"It is also how a design leaves Ready for you when the person asks to clear it (收掉) without saying they do not want it; sandbox_design_delete is for a design they do not want. " +
	"The person can also do this with one tap on the design's page. Drawing a new version (the same topic again) puts the design back to not final by itself, until that version is marked final too."

const schemaDesignFinal = `{"type":"object","required":["designId"],"properties":{` +
	`"designId":{"type":"string","description":"The design: the dsg_… designId from the result of sandbox_draft"},` +
	`"final":{"type":"boolean","default":true,"description":"false puts it back to not final"}}}`

// draftIcons are the icons in render/draft.css (.ic-<name>), in file order; render/test_render.py checks both match.
const draftIcons = "search plus close more more-v back next down up arrow-left arrow-right arrow-up arrow-down menu sidebar settings sliders bell calendar mic send stop copy flag trash edit share heart star home user users chat comment bot image camera video clip file folder link external check check-circle x-circle filter sort refresh download upload lock eye clock history play pause sparkles wand bookmark pin tag globe chart bars grid list info alert help logout wallet cart map phone mail volume thumbs-up thumbs-down zap layers terminal code expand collapse gift trophy smile keyboard circle dot loader book box building briefcase target trend dollar key shield cloud database workflow moon sun"

// Drafts: each phone is a piece of HTML that control screenshots with Chromium and places in a hand-drawn
// phone frame (shoot_screens in render/render.py; a fixed component list couldn't draw chat rooms, floating
// input boxes or sidebars over the screen). 390×878 and 1280×736 match PHONE_AREA and DESK_AREA in render.py.
// The last sentence is the order of work, so the AI is reminded every time it sees the tool.
const draftDescription = "Draw a blueprint, sketch, wireframe or mockup of a screen or tool before it is built (藍圖, 草圖, 草稿), with a link (appUrl) that opens without signing in, for the person and for anyone they send it to. Everyone can circle, talk and write on it; feedback returns to this conversation (fromHuman, or sandbox_report with its reportId and no id) and says who sent it when it is not the person. " +
	"It needs no box. Use it when the person asks for any of these or for a picture of a screen to share, or when a new or changed screen is about to be built, so layout and flow are judged first (feedback from sandbox_review gets the next build, not a draft). " +
	"Any number of boards of up to 6 phones (2 per row; a desktop window takes a row), each one screen of HTML (see html) drawn in gray in a hand-drawn frame, with red and gray notes under it. " +
	"Screens that stay are drawn as they look now, from the existing screens and their code. class=\"new\" marks what is new or different from the product as it is (drawn red), the rest stays gray; scribble unimportant text; unchanged: true on screens that stay. " +
	"The same topic with a note on what changed draws the next version (v2, v3…). " +
	"Designs belong to the person's account and this conversation, not to a box: they stay when a box stops. id is optional: the box of this piece of work, to show the design on that box's page too (drawing never wakes it). " +
	"The picture comes back in this result, and the person sees the same version in their app on the design's page, where they can also step through the phones one at a time. " +
	"sandbox_design_final marks it final once they agree; sandbox_review does that by itself. " +
	"Labels are drawn as written, so they read best in the person's language. " +
	brand.Name + "'s order of work for new or changed work: sandbox_draft (screens) → build in the box → sandbox_review; work that touches no screen leaves the draft out."

// draftHTML describes phones[].html: a tool description is limited to 2048 characters (clients truncate it), so
// the details go here. It is spliced directly into schemaDraft's JSON, so it uses only single quotes and no
// backslashes (tool-parameter checkers expand the constant the same way to read the parameters).
const draftHTML = "The screen: HTML and <style>, without <html>, <head> or <body>. A phone screen is 390×878 CSS px (the frame draws the status bar and home bar), a desktop window 1280×736; position: fixed sits against the screen, so bottom bars, floating buttons and drawers over the page go where they really are. " +
	"Write the real layout and leave colors alone (everything turns gray); class='new' on what is new or changed is drawn red with everything inside it. " +
	"A still picture: no scripts or event handlers, nothing loaded from links (pictures only as data: URLs or <div class='img' data-caption='…'></div>). Styles several screens share go in css. " +
	"Ready classes: muted (gray text), scribble (unimportant text as gray lines; style='--lines:3' for more), img, switch (add on), icons <i class='ic ic-NAME'></i> sized by font-size: " + draftIcons + ". " +
	"Example: <h2 style='margin:16px'>Orders</h2><div class='new' style='position:fixed;right:16px;bottom:16px;width:56px;height:56px;border-radius:50%;background:#333'></div>"

var schemaDraft = `{"type":"object","required":["topic","boards"],"properties":{` +
	`"id":{"type":"string","description":"Optional: the box of this piece of work, to show the design on that box's page too; designs do not need a box"},` +
	`"topic":{"type":"string","maxLength":80,"description":"Short name of this design, the same for every version (\"Box page redesign\"); a new topic starts again at v1"},` +
	`"note":{"type":"string","maxLength":300,"description":"From v2 on: what this version changed, one sentence the person reads first"},` +
	`"css":{"type":"string","maxLength":20000,"description":"Optional CSS every screen of this draft gets before its own html: the app's shared look (bubbles, bars, list rows) written once"},` +
	`"boards":{"type":"array","minItems":1,"description":"One picture each, as many as the screens need: a whole flow goes in one draft, not split into several topics","items":{"type":"object","required":["title","phones"],"properties":{` +
	`"title":{"type":"string","maxLength":80,"description":"What this board shows (\"Outer list: switch between sandboxes and designs\")"},` +
	`"phones":{"type":"array","minItems":1,"maxItems":6,"description":"Two phones side by side per row, at most 3 rows; a desktop window takes a whole row","items":{"type":"object","required":["html"],"properties":{` +
	`"html":{"type":"string","maxLength":30000,"description":"` + draftHTML + `"},` +
	`"desktop":{"type":"boolean","description":"A desktop window (Mac, Windows, web) instead of a phone; it takes a whole row (2 of a board's 6 places, a phone takes 1)"},` +
	`"title":{"type":"string","maxLength":60,"description":"With desktop: the window title"},` +
	`"unchanged":{"type":"boolean","description":"This screen stays as it is: drawn faint and stamped"},` +
	`"notes":{"type":"array","maxItems":8,"items":{"type":"object","required":["text"],"properties":{"text":{"type":"string","maxLength":150},"new":{"type":"boolean"}}},"description":"Notes under the phone: red when new, gray when it stays"}}}}}}}}}`
