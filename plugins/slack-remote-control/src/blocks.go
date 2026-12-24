package main

import (
	"encoding/json"
	"fmt"
)

// block is a block of Slack's Block Kit, or a part of one.
type block map[string]any

// section is a block with a text in mrkdwn.
func section(text string) block {
	return block{"type": "section", "text": block{"type": "mrkdwn", "text": text}}
}

func button(action, label, style, value string) block {
	return block{
		"type": "button", "action_id": action, "style": style, "value": value,
		"text": block{"type": "plain_text", "text": label},
	}
}

// promptBlocks shows a permission request with a button for each verdict. tool is
// the tool's name in mrkdwn.
func promptBlocks(asked permissionRequest, tool string) []block {
	about := "*Permission requested: " + tool + "*"
	if asked.Description != "" {
		about += "\n" + clip(escapeMrkdwn(asked.Description), maxDescriptionLength)
	}
	return []block{
		section(about),
		section("```\n" + plainPreview(clip(asked.Preview, maxPreviewLength)) + "\n```"),
		section(fmt.Sprintf(`Reply "yes %s" or "no %[1]s"`, asked.ID)),
		{"type": "actions", "elements": []block{
			button(allowAction, "Allow", "primary", asked.ID), button(denyAction, "Deny", "danger", asked.ID),
		}},
	}
}

// withBlocks returns a request to post or rewrite with blocks, if any.
func withBlocks(request hubRequest, blocks []block) hubRequest {
	if blocks != nil {
		request.Blocks, _ = json.Marshal(blocks) // Maps of texts always encode.
	}
	return request
}
