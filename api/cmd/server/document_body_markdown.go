package main

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"flow/api/internal/domain"
)

func documentBodyMarkdown(tree map[string]any) string {
	markdown := renderDocumentBlock(tree)
	if strings.TrimSpace(markdown) == "" {
		return ""
	}
	return markdown
}

func documentChildren(node map[string]any) []any {
	children, _ := node["content"].([]any)
	return children
}

func documentNode(value any) map[string]any {
	node, _ := value.(map[string]any)
	return node
}

func documentAttribute(attrs map[string]any, key string) string {
	if value := attrs[key]; value != nil {
		return fmt.Sprint(value)
	}
	return ""
}

var documentMarkdownEscapes = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "\\`", "~", `\~`, "[", `\[`, "]", `\]`)
var documentMarkdownLabelEscapes = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "\n", " ")

func documentMarkdownURL(value string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29").Replace(value))
}

func joinDocumentChildren(node map[string]any, separator string) string {
	var out strings.Builder
	for index, child := range documentChildren(node) {
		if index > 0 {
			out.WriteString(separator)
		}
		out.WriteString(renderDocumentBlock(documentNode(child)))
	}
	return out.String()
}

func renderDocumentBlock(node map[string]any) string {
	attrs := documentNode(node["attrs"])
	switch node["type"] {
	case "text":
		text, _ := node["text"].(string)
		value := documentMarkdownEscapes.Replace(text)
		marks, _ := node["marks"].([]any)
		for index := len(marks) - 1; index >= 0; index-- {
			mark := documentNode(marks[index])
			switch mark["type"] {
			case "bold":
				value = wrapDocumentMark(value, "**", "**")
			case "italic":
				value = wrapDocumentMark(value, "*", "*")
			case "strike":
				value = wrapDocumentMark(value, "~~", "~~")
			case "underline":
				value = wrapDocumentMark(value, "<u>", "</u>")
			case "code":
				delimiter := "`"
				for strings.Contains(text, delimiter) {
					delimiter += "`"
				}
				value = delimiter + text + delimiter
			case "link":
				link := documentNode(mark["attrs"])
				value = "[" + value + "](" + documentMarkdownURL(documentAttribute(link, "href")) + ")"
			}
		}
		return value
	case "paragraph":
		return joinDocumentChildren(node, "")
	case "doc", "listItem", "taskItem", "detailsContent", "tableCell", "tableHeader":
		return joinDocumentChildren(node, "\n\n")
	case "details":
		open := ""
		if attrs["open"] == true {
			open = " open"
		}
		return "<details" + open + ">\n" + joinDocumentChildren(node, "") + "\n</details>"
	case "detailsSummary":
		return "<summary>" + joinDocumentChildren(node, "") + "</summary>\n"
	case "heading":
		level, _ := strconv.Atoi(documentAttribute(attrs, "level"))
		return strings.Repeat("#", max(1, min(level, 6))) + " " + joinDocumentChildren(node, "")
	case "blockquote":
		return "> " + strings.ReplaceAll(joinDocumentChildren(node, "\n\n"), "\n", "\n> ")
	case "bulletList", "orderedList", "taskList":
		start, _ := strconv.Atoi(documentAttribute(attrs, "start"))
		var lines []string
		for index, child := range documentChildren(node) {
			item := documentNode(child)
			prefix := "- "
			switch node["type"] {
			case "orderedList":
				prefix = fmt.Sprintf("%d. ", max(1, start)+index)
			case "taskList":
				prefix = "- [ ] "
				if documentNode(item["attrs"])["checked"] == true {
					prefix = "- [x] "
				}
			}
			lines = append(lines, prefix+strings.ReplaceAll(renderDocumentBlock(item), "\n", "\n"+strings.Repeat(" ", len(prefix))))
		}
		return strings.Join(lines, "\n")
	case "codeBlock":
		return "```" + documentAttribute(attrs, "language") + "\n" + documentLiteralText(node) + "\n```"
	case "mathBlock":
		return "$$\n" + documentLiteralText(node) + "\n$$"
	case "diagram":
		return "```mermaid\n" + strings.TrimSpace(documentAttribute(attrs, "source")) + "\n```\n"
	case "hardBreak":
		return "  \n"
	case "horizontalRule":
		return "---"
	case "mention":
		label := documentAttribute(attrs, "label")
		if domain.IsUserMention(attrs) {
			return "@" + label
		}
		if href := documentAttribute(attrs, "href"); href != "" {
			return "[" + documentMarkdownLabelEscapes.Replace(label) + "](" + documentMarkdownURL(href) + ")"
		}
		return label
	case "image":
		title := documentAttribute(attrs, "title")
		if title != "" {
			title = ` "` + title + `"`
		}
		return "![" + documentAttribute(attrs, "alt") + "](" + encodeDirectiveURL(documentAttribute(attrs, "src")) + title + ")"
	case "file":
		return fmt.Sprintf("::file[%s](%s){size=%q type=%q}", attachmentEmbedLabel(firstNonEmpty(documentAttribute(attrs, "title"), "File")),
			encodeDirectiveURL(documentAttribute(attrs, "src")), documentAttribute(attrs, "size"), documentAttribute(attrs, "contentType"))
	case "video":
		return "::video[" + documentAttribute(attrs, "title") + "](" + encodeDirectiveURL(documentAttribute(attrs, "src")) + ")"
	case "embed":
		return documentAttribute(attrs, "src") + "\n"
	case "callout":
		color := firstNonEmpty(documentAttribute(attrs, "color"), "cyan")
		icon := strings.NewReplacer(`"`, "", "{", "", "}", "", "\n", "").Replace(documentAttribute(attrs, "icon"))
		if icon != "" {
			color += ` icon="` + icon + `"`
		}
		return ":::callout{" + color + "}\n" + strings.TrimRight(joinDocumentChildren(node, "\n\n"), "\n") + "\n:::\n"
	case "table":
		var lines []string
		for index, row := range documentChildren(node) {
			var cells []string
			for _, cell := range documentChildren(documentNode(row)) {
				cells = append(cells, strings.NewReplacer("|", `\|`, "\n", " ").Replace(renderDocumentBlock(documentNode(cell))))
			}
			lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
			if index == 0 {
				lines = append(lines, "|"+strings.Repeat(" --- |", len(cells)))
			}
		}
		return strings.Join(lines, "\n")
	default:
		return joinDocumentChildren(node, "\n\n")
	}
}

func wrapDocumentMark(value, open, close string) string {
	left := strings.TrimLeftFunc(value, unicode.IsSpace)
	text := strings.TrimRightFunc(left, unicode.IsSpace)
	if text == "" {
		return value
	}
	return value[:len(value)-len(left)] + open + text + close + left[len(text):]
}

func documentLiteralText(node map[string]any) string {
	var out strings.Builder
	for _, child := range documentChildren(node) {
		text, _ := documentNode(child)["text"].(string)
		out.WriteString(text)
	}
	return out.String()
}
