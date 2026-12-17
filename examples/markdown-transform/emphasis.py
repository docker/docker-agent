#!/usr/bin/env python3
"""Display-only status pills served over newline-delimited JSON-RPC 2.0.

Code spans and fenced blocks stay unchanged.
"""
import json
import re
import sys

COLORS = {"Done": 32, "Passed": 32, "Failed": 31, "Blocked": 31, "Needs you": 33}
MARKER = re.compile(r"\[\[(Done|Passed|Failed|Blocked|Needs you)\]\]")
BACKTICKS = re.compile(r"`+")
# Container prefixes (blockquotes, list markers, indentation) may precede a
# fence; a closing fence continues its container, so it has no list marker.
QUOTES = r"(?:[ \t]*>)*"
LIST_MARKER = r"(?:[ \t]*(?:[-+*]|\d{1,9}[.)])[ \t]+)?"
FENCE = re.compile(rf"^{QUOTES}{LIST_MARKER}[ \t]*(`{{3,}}|~{{3,}})")
CLOSING_FENCE = re.compile(rf"^{QUOTES}[ \t]*(`{{3,}}|~{{3,}})[ \t]*$")


def pill(match):
    return f"\033[{COLORS[match[1]]};7m {match[1]} \033[27;39m"


def decorate_inline(text):
    """Styles markers outside code spans: a run of n backticks opens a span
    closed by the next run of exactly n backticks."""
    out = []
    pos = 0
    runs = list(BACKTICKS.finditer(text))
    i = 0
    while i < len(runs):
        opener = runs[i]
        closer = next((j for j in range(i + 1, len(runs)) if len(runs[j][0]) == len(opener[0])), None)
        if closer is None:
            i += 1
            continue
        out.append(MARKER.sub(pill, text[pos:opener.start()]))
        out.append(text[opener.start():runs[closer].end()])
        pos = runs[closer].end()
        i = closer + 1
    out.append(MARKER.sub(pill, text[pos:]))
    return "".join(out)


def decorate(markdown):
    """Decorates per paragraph, so code spans may cross line breaks."""
    out = []
    paragraph = []
    fence = None

    def flush():
        out.append(decorate_inline("".join(paragraph)))
        paragraph.clear()

    for line in markdown.splitlines(keepends=True):
        if fence:
            closing = CLOSING_FENCE.match(line)
            if closing and closing[1][0] == fence[0] and len(closing[1]) >= len(fence):
                fence = None
            out.append(line)
        elif opening := FENCE.match(line):
            flush()
            fence = opening[1]
            out.append(line)
        elif line.strip():
            paragraph.append(line)
        else:
            flush()
            out.append(line)
    flush()
    return "".join(out)


def reply(request):
    if request.get("method") != "markdown/transform":
        return {"error": {"code": -32601, "message": "method not found"}}
    params = request["params"]
    markdown = params["markdown"]
    if params["message_type"] == "assistant":
        markdown = decorate(markdown)
    return {"result": {"markdown": markdown}}


for line in sys.stdin:
    request = json.loads(line)
    if "id" in request:
        print(json.dumps({"jsonrpc": "2.0", "id": request["id"], **reply(request)}), flush=True)
