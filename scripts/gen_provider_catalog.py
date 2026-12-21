#!/usr/bin/env python3
"""Regenerate pkg/catalog/provider_registry.go from an upstream registry checkout.

Usage:
    git clone --depth 1 https://github.com/diegosouzapw/OmniRoute /tmp/omniroute
    python3 scripts/gen_provider_catalog.py /tmp/omniroute

Sources of truth:
  * open-sse/config/providers/registry/**/index.ts  (chat providers)
  * open-sse/config/audioRegistry.ts                (TTS / STT providers)
  * open-sse/config/searchRegistry.ts               (web search providers)
  * src/shared/constants/providers/**               (names, categories, sites)

GoRoute executes a provider when it has an adapter for the provider's wire
format. The generated `Compatible` flag states that truthfully and
`Credential` names the credential a user must supply.
"""

import json
import os
import re
import shutil
import subprocess
import sys
from collections import Counter

OUT = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                   "pkg", "catalog", "provider_registry.go")

NATIVE = {"kiro": "kiro", "antigravity": "antigravity", "agy": "antigravity",
          "codex": "codex", "copilot": "copilot", "cursor": "cursor",
          "bedrock": "bedrock"}
FORMAT_TYPE = {"openai": "openai", "claude": "anthropic", "gemini": "gemini",
               "antigravity": "antigravity", "kiro": "kiro", "cursor": "cursor",
               "openai-responses": "openai-responses"}

SPECIAL = {
    "gemini": dict(type="openai", base="https://generativelanguage.googleapis.com/v1beta/openai", auth="bearer"),
    "agentrouter": dict(type="openai", base="https://api.agentrouter.org/v1", auth="bearer"),
    "minimax-code": dict(base="minimax-code://gateway", auth="none", type="stdio", format="stdio"),
    "zcode": dict(base="zcode://app-server/stdio", auth="none", type="stdio", format="stdio"),
    "mistral": dict(type="mistral", base="https://api.mistral.ai/v1", auth="bearer"),
}

# Providers upstream executes through its default (OpenAI-compatible) executor
# even though they have no chat registry entry. Endpoints, auth headers and
# path quirks are taken from upstream's source:
#
#   azure-openai / azure-ai   open-sse/executors/azure-openai.ts, azure-ai.ts,
#                            open-sse/config/azureAi.ts
#   datarobot                open-sse/config/datarobot.ts
#   watsonx                  open-sse/config/watsonx.ts
#   oci                      open-sse/config/oci.ts
#   sap                      open-sse/config/sap.ts
#   9router                  open-sse/executors/ninerouter.ts (127.0.0.1:20130)
#   cliproxyapi              open-sse/executors/cliproxyapi.ts (127.0.0.1:8317)
#   clarifai                 src/lib/providers/validation/embeddingProviders.ts
#   atlascloud               open-sse/config/providers/registry/atlascloud/index.ts
#   fenayai / thebai         src/app/api/providers/[id]/models/discovery/providerModelsConfig.ts
#   kimi-coding-apikey       open-sse/config/providers/registry/kimi/coding/runtime.ts
#   gitlab PAT               open-sse/executors/gitlab.ts (code_suggestions wire)
#   empower                  gateways.ts apiHint (https://app.empower.dev/api/v1)
#   vertex-partner           open-sse/executors/vertex.ts (OpenAI-compatible MaaS)
#
# "needs_base" rows have no fixed endpoint in upstream either: the caller
# supplies the resource/deployment URL, so the catalog keeps BaseURL empty and
# marks them executable behind that configuration.
OPENAI_PROFILES = {
    "360ai": dict(auth="bearer", needs_base=True),
    "9router": dict(base="http://127.0.0.1:20130/v1", auth="bearer"),
    "atlascloud": dict(base="https://api.atlascloud.ai/v1", auth="bearer"),
    "auto": dict(auth="none", type="auto"),
    "azure-ai": dict(kind="azure-ai", auth="api-key", needs_base=True),
    "azure-openai": dict(kind="azure-openai", auth="api-key", needs_base=True),
    "byteplus": dict(base="https://ark.ap-southeast.bytepluses.com/api/v3", auth="bearer"),
    "auggie": dict(base="auggie://cli/stdio", auth="none", type="stdio", format="stdio"),
    "codex-app-server": dict(base="codex-app-server://cli/websocket", auth="none", type="stdio",
                             format="stdio"),
    "copilot-m365-web": dict(base="wss://substrate.office.com/m365Copilot/Chathub", auth="cookie",
                             type="ws", format="ws"),
    "copilot-web": dict(base="wss://copilot.microsoft.com/c/api/chat?api-version=2", auth="cookie",
                        type="ws", format="ws"),
    "amazon-q": dict(base="https://q.us-east-1.amazonaws.com", auth="bearer", type="kiro",
                     format="kiro"),
    "codex-cloud": dict(base="https://api.openai.com/v1", auth="bearer", type="task", format="task"),
    "devin": dict(base="https://api.devin.ai/v1", auth="bearer", type="task", format="task"),
    "jules": dict(base="https://jules.googleapis.com/v1alpha", auth="x-goog-api-key", type="task",
                  format="task"),
    "poe-web": dict(base="https://www.poe.com", auth="cookie", type="poe", format="poe"),
    "zed": dict(base="https://cloud.zed.dev", auth="bearer", type="zed", format="zed"),
    "adobe-firefly": dict(base="https://firefly-3p.ff.adobe.io", auth="bearer", type="task",
                          format="task"),
    "devin-cli": dict(base="devin://acp/stdio", auth="none", type="stdio", format="stdio"),
    "devin-cli-agentic": dict(base="devin://acp/stdio", auth="none", type="stdio", format="stdio"),
    "renderhour": dict(base="https://renderhour.com", auth="bearer", type="task", format="task"),
    # Decisions-only provider: upstream dispatches it from POST /v1/systemone
    # (native api.typesafe.ai wire), never from a chat executor.
    "typesafe": dict(base="https://api.typesafe.ai", auth="bearer", type="systemone",
                     format="systemone"),
    # Decisions-only provider: the SubQ registry row is dispatched from
    # POST /v1/systemone (api.subq.ai/v1/systemone), never a chat executor.
    "subq": dict(base="https://api.subq.ai/v1/systemone", auth="bearer", type="systemone",
                 format="systemone"),
    "clarifai": dict(base="https://api.clarifai.com/v2/ext/openai/v1", auth="authorization-key"),
    "cliproxyapi": dict(base="http://127.0.0.1:8317/v1", auth="bearer"),
    "datarobot": dict(base="https://app.datarobot.com", kind="datarobot", auth="bearer"),
    "empower": dict(base="https://app.empower.dev/api/v1", auth="bearer"),
    "fenayai": dict(base="https://fenayai.com/v1", auth="bearer"),
    "getgoapi": dict(auth="bearer", needs_base=True),
    "gitlab": dict(base="https://gitlab.com/api/v4/code_suggestions", kind="gitlab",
                   auth="bearer", type="gitlab"),
    "gitlab-duo": dict(base="https://gitlab.com/api/v4/code_suggestions", kind="gitlab",
                       auth="bearer", type="gitlab"),
    "jembatanai": dict(base="https://freeai.jembatanai.com/v1", auth="bearer"),
    "jina-reader": dict(base="https://r.jina.ai", auth="bearer", type="fetch", format="fetch"),
    "tinyfish": dict(base="https://api.fetch.tinyfish.ai", auth="x-api-key", type="fetch",
                     format="fetch"),
    "kimi-coding": dict(base="https://api.kimi.com/coding/v1/messages?beta=true",
                        auth="x-api-key", type="anthropic"),
    "kimi-coding-apikey": dict(base="https://api.kimi.com/coding/v1", auth="x-api-key"),
    "laozhang": dict(auth="bearer", needs_base=True),
    "nomic": dict(auth="bearer", needs_base=True),
    "oci": dict(base="https://inference.generativeai.us-chicago-1.oci.oraclecloud.com/openai/v1",
                kind="oci", auth="bearer"),
    "piapi": dict(auth="bearer", needs_base=True),
    "sap": dict(kind="sap", auth="bearer", needs_base=True),
    "thebai": dict(base="https://api.theb.ai/v1", auth="bearer"),
    "ttoken": dict(base="https://api.ttoken.dev/v1", auth="bearer"),
    "v0-vercel-web": dict(base="https://v0.dev/api/chat", auth="cookie", type="web-cookie"),
    "venice-web": dict(base="https://outerface.venice.ai/api/inference/chat",
                       auth="cookie", type="venice"),
    "vertex-partner": dict(kind="vertex", auth="bearer", needs_base=True),
    "watsonx": dict(base="https://ca-tor.ml.cloud.ibm.com/ml/gateway/v1", kind="watsonx", auth="bearer"),
}

# Rows upstream never executes; the reason states the observable behaviour.
UNSUPPORTED_REASONS = {
    # Evidenced reject: upstream itself disables this executor. Its
    # open-sse/handlers/videoGeneration/googleFlowHandler.ts returns 501 for
    # every call (#10285) and open-sse/config/videoRegistry.ts marks the entry
    # `unsupported` because the submit/poll paths 404, the only working
    # endpoint rejects the stored OAuth bearer (401), and a headed-browser
    # reCAPTCHA session is required for mutations.
    "googleflow": (
        "Disabled upstream: open-sse/handlers/videoGeneration/googleFlowHandler.ts "
        "returns 501 for every call (#10285) and open-sse/config/videoRegistry.ts marks the "
        "provider unsupported — the submit/poll paths 404 and only a headed-browser reCAPTCHA "
        "session can call the working endpoint."
    ),
}

CATEGORY_BY_FAMILY = {
    "frontier-labs": "frontier", "inference-hosts": "inference",
    "gateways": "gateway", "enterprise-cloud": "cloud", "regional": "asia",
    "specialty-media": "media", "beatapi": "gateway",
    "empiriolabs": "gateway", "unifically": "gateway", "onomeo": "gateway",
}
CATEGORY_BY_FILE = {
    "oauth.ts": "oauth", "local.ts": "local", "noauth.ts": "no-auth",
    "search.ts": "search", "audio.ts": "audio", "cloud-agent.ts": "cloud-agent",
    "upstream-proxy.ts": "gateway", "system.ts": "system",
    "web-cookie.ts": "web-cookie",
}


def category_for(path, cat_root):
    rel = path.replace(cat_root + "/", "")
    if rel.startswith("apikey/"):
        family = rel.split("/")[1] if "/" in rel else ""
        return CATEGORY_BY_FAMILY.get(family, "gateway")
    return CATEGORY_BY_FILE.get(rel, "gateway")


def balanced(text, start, open_ch, close_ch):
    """Return the balanced block starting at the first open_ch after start."""
    i = text.find(open_ch, start)
    if i == -1:
        return ""
    depth, j = 0, i
    while j < len(text):
        ch = text[j]
        if ch == open_ch:
            depth += 1
        elif ch == close_ch:
            depth -= 1
            if depth == 0:
                return text[i:j + 1]
        elif ch == '"' and open_ch != '"':
            # Skip string literals so brackets inside them do not count.
            j += 1
            while j < len(text):
                if text[j] == "\\":
                    j += 2
                    continue
                if text[j] == '"':
                    break
                j += 1
        j += 1
    return text[i:]


def parse_catalog(root):
    cat_root = os.path.join(root, "src/shared/constants/providers")
    names = {}
    obj_re = re.compile(
        r'\n  (?:"([a-z0-9][a-z0-9_.-]*)"|([a-z0-9][a-z0-9_.-]*)):\s*\{\n(.*?)\n  \},', re.S)
    for dp, _, files in os.walk(cat_root):
        for fn in files:
            if not fn.endswith(".ts"):
                continue
            path = os.path.join(dp, fn)
            text = open(path, encoding="utf-8").read()
            for m in obj_re.finditer(text):
                key = m.group(1) or m.group(2)
                body = m.group(3)
                pid = re.search(r'\bid:\s*"([^"]+)"', body)
                name = re.search(r'\bname:\s*"([^"]+)"', body)
                if not pid or not name or pid.group(1) != key:
                    continue
                website = re.search(r'\bwebsite:\s*"([^"]+)"', body)
                hint = re.search(r'\bauthHint:\s*\n?\s*"([^"]*)"', body)
                names[pid.group(1)] = dict(
                    name=name.group(1),
                    website=website.group(1) if website else "",
                    category=category_for(path, cat_root),
                    hint=hint.group(1) if hint else "",
                    free="hasFree: true" in body,
                )
    return names, cat_root


def collect_url_constants(root):
    """Map exported URL constants (in shared.ts and provider modules) so
    `baseUrl: SOME_CONST` resolves the same way the upstream registry does."""
    consts = {}
    for dp, _, files in os.walk(os.path.join(root, "open-sse/config")):
        for fn in files:
            if not fn.endswith(".ts"):
                continue
            text = open(os.path.join(dp, fn), encoding="utf-8").read()
            for m in re.finditer(
                    r'export const ([A-Z][A-Z0-9_]*)\s*(?::\s*[\w<>\[\]| ]+)?\s*=\s*[`"](https?://[^`"\s]+)[`"]',
                    text):
                consts.setdefault(m.group(1), m.group(2))
            # Template literals composed from already-known constants, e.g.
            # `export const X_URL = `${X_BASE}/chat/completions``.
            for m in re.finditer(
                    r'export const ([A-Z][A-Z0-9_]*)\s*=\s*`([^`]+)`', text):
                name, value = m.group(1), m.group(2)
                for _ in range(3):
                    value = re.sub(r'\$\{([A-Z][A-Z0-9_]*)\}',
                                   lambda mm: consts.get(mm.group(1), mm.group(0)), value)
                if "${" not in value and value.startswith("http"):
                    consts.setdefault(name, value)
    return consts


def collect_string_constants(root):
    """Exported string constants used inside registry header maps, e.g.
    `headers: { "User-Agent": CODEBUDDY_CN_USER_AGENT }`."""
    consts = {}
    for dp, _, files in os.walk(os.path.join(root, "open-sse/config")):
        for fn in files:
            if not fn.endswith(".ts"):
                continue
            text = open(os.path.join(dp, fn), encoding="utf-8").read()
            for m in re.finditer(
                    r'export const ([A-Za-z_][A-Za-z0-9_]*)\s*(?::\s*[^=]+?)?\s*=\s*"([^"]*)"', text):
                consts.setdefault(m.group(1), m.group(2))
    return consts


def parse_registry(root):
    reg_root = os.path.join(root, "open-sse/config/providers/registry")
    url_consts = collect_url_constants(root)
    string_consts = collect_string_constants(root)
    reg = {}
    for dp, _, files in os.walk(reg_root):
        if "index.ts" not in files:
            continue
        text = open(os.path.join(dp, "index.ts"), encoding="utf-8").read()

        # Provider entries may reference a sibling constant's field
        # (e.g. `baseUrl: xaiProvider.baseUrl`), so keep the object bodies
        # declared in this file addressable by const name.
        const_bodies = {}
        for cm in re.finditer(r'const\s+([A-Za-z_][A-Za-z0-9_]*)(?:\s*:\s*[\w.]+)?\s*=\s*\{', text):
            cb = balanced(text, cm.end() - 1, "{", "}")
            if cb:
                const_bodies[cm.group(1)] = cb

        # Local string constants feed template-literal endpoints, e.g.
        # `const API_ROOT = "https://api.nova.amazon.com/v1"` used as
        # baseUrl: `${API_ROOT}/chat/completions`.
        file_consts = dict(url_consts)
        for cm in re.finditer(r'\bconst\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*"([^"]+)"', text):
            file_consts.setdefault(cm.group(1), cm.group(2))

        def resolve_url(value):
            """Substitute ${CONST} references a local template literal uses."""
            for _ in range(4):
                if "${" not in value:
                    break
                value = re.sub(
                    r'\$\{([A-Za-z_][A-Za-z0-9_]*)\}',
                    lambda mm: file_consts.get(mm.group(1), mm.group(0)), value)
            return "" if "${" in value else value

        def parse_headers(body):
            """Static headers every request to this provider carries, e.g.
            `headers: { "X-KILOCODE-EDITORNAME": "GoRoute" }`. Only the entry's
            own two-space-indented map is read; nested alternate formats have
            their own transport."""
            hm = re.search(r'^  headers:\s*\{', body, re.M)
            if not hm:
                return {}
            hb = balanced(body, hm.end() - 1, "{", "}")
            if not hb:
                return {}
            out = {}
            pattern = (r'(?:"([^"]+)"|\'([^\']+)\'|([A-Za-z0-9_-]+))\s*:\s*'
                       r'(?:"([^"]*)"|`([^`]*)`|([A-Za-z_][A-Za-z0-9_.]*))')
            for km in re.finditer(pattern, hb):
                key = km.group(1) or km.group(2) or km.group(3)
                if km.group(4) is not None:
                    out[key] = km.group(4)
                elif km.group(5) is not None:
                    out[key] = resolve_url(km.group(5))
                else:
                    name = km.group(6)
                    out[key] = file_consts.get(name) or string_consts.get(name, "")
            return {k: v for k, v in out.items() if v}

        # A file may declare more than one RegistryEntry (e.g. mlx ships two).
        # Parse only those object bodies so model-level `id:` fields and helper
        # consts cannot be mistaken for the provider id.
        blocks = []
        for m in re.finditer(r'RegistryEntry\s*=\s*\{', text):
            body = balanced(text, m.end() - 1, "{", "}")
            if body:
                blocks.append(body)
        if not blocks:
            blocks = [text]

        for body in blocks:
            mid = re.search(r'^\s*id:\s*"([^"]+)"', body, re.M)
            if not mid:
                continue
            pid = mid.group(1)

            def field(name, _body=body):
                fm = re.search(r'^\s*%s:\s*"([^"]+)"' % name, _body, re.M)
                return fm.group(1).replace('\\"', '"') if fm else ""

            fmt = field("format")
            base = field("baseUrl")
            if not base:
                template = re.search(r'^\s*baseUrl:\s*`([^`]+)`', body, re.M)
                if template:
                    base = resolve_url(template.group(1))
            if not base:
                ref = re.search(r'^\s*baseUrl:\s*([A-Z][A-Z0-9_]*)\s*,', body, re.M)
                if ref:
                    base = url_consts.get(ref.group(1), "")
            if not base:
                member = re.search(r'^\s*baseUrl:\s*([A-Za-z_][A-Za-z0-9_]*)\.(\w+)\s*,', body, re.M)
                if member:
                    target = const_bodies.get(member.group(1), "")
                    fm = re.search(r'^\s*%s:\s*"([^"]+)"' % member.group(2), target, re.M)
                    if fm:
                        base = fm.group(1)
                    else:
                        fm = re.search(r'^\s*%s:\s*`([^`]+)`' % member.group(2), target,
                                       re.M)
                        if fm:
                            base = resolve_url(fm.group(1))
            local = field("localDefault")
            auth_header = field("authHeader")
            auth_type = field("authType")
            alias = field("alias")
            executor = field("executor")

            models = []
            mi = body.find("models: [")
            if mi != -1:
                for model in re.finditer(r'\{\s*id:\s*"([^"]+)"', balanced(body, mi, "[", "]")):
                    if model.group(1) not in models:
                        models.append(model.group(1))

            normalized = base
            for suffix in ("/chat/completions", "/messages", "/responses",
                           "/completions", "/embeddings"):
                if normalized.endswith(suffix):
                    normalized = normalized[:-len(suffix)]
            normalized = normalized.rstrip("/")
            if not fmt and normalized.endswith("/chat"):
                fmt = "openai"
            if not fmt and ("chat/completions" in base or auth_type in ("apikey", "") or not base):
                fmt = "openai"
            if not normalized and local:
                normalized = local.rstrip("/")

            reg[pid] = dict(id=pid, format=fmt, base=normalized,
                            auth_header=auth_header, auth_type=auth_type,
                            alias=alias, executor=executor, models=models[:60],
                            headers=parse_headers(body))
    return reg


def parse_media(root, url_consts):
    """Parse the image / video / music provider registries into per-kind rows."""
    out = {}
    sources = (("open-sse/config/imageRegistryData.ts", "image"),
               ("open-sse/config/videoRegistry.ts", "video"),
               ("open-sse/config/musicRegistry.ts", "music"))
    for rel, kind in sources:
        path = os.path.join(root, rel)
        if not os.path.exists(path):
            continue
        text = open(path, encoding="utf-8").read()
        for m in re.finditer(r'\n  "?([a-z0-9][a-z0-9_.-]*)"?\s*:\s*\{', text):
            pid = m.group(1)
            body = balanced(text, m.end() - 1, "{", "}")
            if not body:
                continue

            def field(name, _body=body):
                fm = re.search(r'\b%s:\s*"([^"]+)"' % name, _body)
                return fm.group(1) if fm else ""

            base = field("baseUrl")
            if not base:
                ref = re.search(r'\bbaseUrl:\s*([A-Z][A-Z0-9_]*)', body)
                if ref:
                    base = url_consts.get(ref.group(1), "")
            fmt = field("format")
            auth = field("authHeader")
            # xAI image entries spread XAI_IMAGE_CONFIG, whose baseUrl lives in
            # the exported const rather than the entry body.
            if kind == "image" and pid in ("xai", "xai-oauth") and not base:
                base, fmt, auth = ("https://api.x.ai/v1/images/generations",
                                   "xai-image", "bearer")
            if not fmt or not base:
                continue
            models = []
            mi = body.find("models: [")
            if mi != -1:
                for mm in re.finditer(r'\{\s*id:\s*"([^"]+)"', balanced(body, mi, "[", "]")):
                    if mm.group(1) not in models:
                        models.append(mm.group(1))
            out[(kind, pid)] = dict(kind=kind, base=base.rstrip("/"), status=field("statusUrl"),
                                    pro=field("proUrl"),
                                    format=fmt, auth_header=auth, auth_type=field("authType") or "apikey",
                                    models=models[:40])
    return out


def parse_audio(root):
    """Merge AUDIO_TRANSCRIPTION_PROVIDERS and AUDIO_SPEECH_PROVIDERS."""
    path = os.path.join(root, "open-sse/config/audioRegistry.ts")
    text = open(path, encoding="utf-8").read()
    entries = {}
    for const in ("AUDIO_TRANSCRIPTION_PROVIDERS", "AUDIO_SPEECH_PROVIDERS"):
        marker = "export const %s" % const
        start = text.find(marker)
        if start == -1:
            continue
        block = balanced(text, start, "{", "}")
        for m in re.finditer(r'\n  "?([a-z0-9][a-z0-9_.-]*)"?:\s*\{', block):
            pid = m.group(1)
            body = balanced(block, m.end() - 1, "{", "}")
            if not body:
                continue
            def field(name):
                fm = re.search(r'^\s*%s:\s*"([^"]+)"' % name, body, re.M)
                return fm.group(1) if fm else ""
            base = field("baseUrl")
            if not base:
                continue
            models = []
            mm = body.find("models: [")
            if mm != -1:
                for item in re.finditer(r'\{\s*id:\s*"([^"]+)"', balanced(body, mm, "[", "]")):
                    if item.group(1) not in models:
                        models.append(item.group(1))
            entry = entries.setdefault(pid, dict(id=pid, base="", auth_type="",
                                                 auth_header="", models=[]))
            entry["base"] = base
            entry["auth_type"] = field("authType") or entry["auth_type"]
            entry["auth_header"] = field("authHeader") or entry["auth_header"]
            entry["format"] = field("format")
            for model in models:
                if model not in entry["models"]:
                    entry["models"].append(model)
    return entries


def parse_family_registry(root, rel, const_name, formats, default_auth="bearer"):
    """Parse a flat {provider: {baseUrl, authHeader, models[]}} registry."""
    path = os.path.join(root, rel)
    if not os.path.exists(path):
        return {}
    text = open(path, encoding="utf-8").read()
    marker = text.find("export const %s" % const_name)
    block = balanced(text, marker, "{", "}") if marker != -1 else text
    entries = {}
    for m in re.finditer(r'\n  "?([a-z0-9][a-z0-9_.-]*)"?\s*:\s*\{', block):
        pid = m.group(1)
        body = balanced(block, m.end() - 1, "{", "}")
        if not body:
            continue

        def field(name):
            fm = re.search(r'^\s*%s:\s*"([^"]+)"' % name, body, re.M)
            return fm.group(1) if fm else ""

        models = []
        mi = body.find("models: [")
        if mi != -1:
            for mm in re.finditer(r'\{\s*id:\s*"([^"]+)"', balanced(body, mi, "[", "]")):
                if mm.group(1) not in models:
                    models.append(mm.group(1))
        entries[pid] = dict(base=field("baseUrl").rstrip("/"),
                            status=field("statusUrl"),
                            format=formats.get(pid, ""),
                            auth_header=field("authHeader") or default_auth,
                            auth_type=field("authType") or "apikey",
                            models=models[:40])
    return entries


def parse_search(root):
    path = os.path.join(root, "open-sse/config/searchRegistry.ts")
    text = open(path, encoding="utf-8").read()
    start = text.find("export const SEARCH_PROVIDERS")
    if start == -1:
        return {}
    block = balanced(text, start, "{", "}")
    entries = {}
    for m in re.finditer(r'\n  "?([a-z0-9][a-z0-9_.-]*)"?:\s*\{', block):
        pid = m.group(1)
        body = balanced(block, m.end() - 1, "{", "}")
        if not body:
            continue

        def field(name):
            fm = re.search(r'^\s*%s:\s*"([^"]+)"' % name, body, re.M)
            return fm.group(1) if fm else ""

        base = field("baseUrl")
        if not base:
            continue
        entries[pid] = dict(id=pid, name=field("name"), base=base,
                            auth_type=field("authType"), auth_header=field("authHeader"))
    return entries


def parse_provider_registry(root, rel, format_for):
    """Parse a {id: {baseUrl, authHeader, authType, models}} registry (moderation,
    embedding, rerank) into per-provider rows."""
    path = os.path.join(root, rel)
    if not os.path.exists(path):
        return {}
    text = open(path, encoding="utf-8").read()
    entries = {}
    for m in re.finditer(r'\n  "?([a-z0-9][a-z0-9_.-]*)"?\s*:\s*\{', text):
        pid = m.group(1)
        body = balanced(text, m.end() - 1, "{", "}")
        if not body:
            continue

        def field(name, _body=body):
            fm = re.search(r'\b%s:\s*"([^"]+)"' % name, _body)
            return fm.group(1) if fm else ""

        base = field("baseUrl")
        if not base:
            continue
        models = []
        mi = body.find("models: [")
        if mi != -1:
            for mm in re.finditer(r'\{\s*id:\s*"([^"]+)"', balanced(body, mi, "[", "]")):
                if mm.group(1) not in models:
                    models.append(mm.group(1))
        entries[pid] = dict(id=pid, base=base.rstrip("/"),
                            format=format_for(pid, body, field),
                            auth_header=field("authHeader") or "bearer",
                            auth_type=field("authType") or "apikey",
                            models=models[:40])
    return entries


def embedding_format(pid, body, field):
    if "nativeInvokeProtocol" in body:
        return "bedrock"
    if "tokenField" in body or "identityHeaders" in body:
        return "github-copilot"
    if "singleTextProtocol" in body:
        return "clova"
    if pid == "cohere":
        return "cohere"
    return "openai"


def rerank_format(pid, body, field):
    return field("format") or "cohere"


def moderation_format(pid, body, field):
    return "openai"


def credential_kind(auth_type, auth_header, base):
    if base and not (base.startswith("http://") or base.startswith("https://")):
        return "cli"
    if auth_header.lower() == "cookie":
        return "cookie"
    if auth_type == "oauth":
        return "oauth"
    if auth_type in ("none", ""):
        return "none"
    return "api_key"


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: gen_provider_catalog.py /path/to/upstream")
    root = sys.argv[1]
    names, cat_root = parse_catalog(root)
    chat = parse_registry(root)
    audio = parse_audio(root)
    search = parse_search(root)
    media = parse_media(root, collect_url_constants(root))
    ocr = parse_family_registry(root, "open-sse/config/ocrRegistry.ts", "OCR_PROVIDERS", {
        "mistral": "mistral",
        "azure-document-intelligence": "azure-di",
        "vertex-deepseek-ocr": "vertex-deepseek",
    })
    upscale = parse_family_registry(root, "open-sse/config/upscaleRegistry.ts", "UPSCALE_PROVIDERS", {
        "adobe-firefly": "adobe-firefly-upscale",
        "stability-ai": "stability-upscale",
        "topaz": "topaz-upscale",
        "syntx": "syntx-upscale",
    }, default_auth="bearer")
    embedding = parse_provider_registry(root, "open-sse/config/embeddingRegistry.ts", embedding_format)
    rerank = parse_provider_registry(root, "open-sse/config/rerankRegistry.ts", rerank_format)
    moderation = parse_provider_registry(root, "open-sse/config/moderationRegistry.ts", moderation_format)

    # Wire protocols pkg/media executes (mirrors pkg/catalog/media.go).
    IMAGE_FORMATS = {"openai", "xai-image", "black-forest-labs", "stability-ai",
                     "fal-ai", "ideogram-image", "recraft", "minimax-image",
                     "hyperbolic", "nvidia-nim", "gemini-ai-image", "huggingface-image",
                     "segmind", "nanobanana"}
    VIDEO_FORMATS = {"xai-video", "minimax-video", "runwayml", "dashscope-video",
                     "together-video", "fal-ai-video", "segmind"}
    MUSIC_FORMATS = {"elevenlabs-music", "minimax-music", "gemini-lyria", "vertex-lyria",
                     "fal-ai-music", "kie-music", "udio-music", "comfyui", "syntx-music"}
    OCR_FORMATS = {"mistral", "azure-di", "vertex-deepseek"}
    # Azure Document Intelligence and Vertex DeepSeek OCR take the caller's
    # resource/deployment endpoint, so they are executable without a registry
    # base URL.
    OCR_CONFIGURED_BASE = {"azure-di", "vertex-deepseek"}
    UPSCALE_FORMATS = {"stability-upscale", "topaz-upscale", "syntx-upscale"}
    EMBEDDING_FORMATS = {"openai", "cohere", "clova", "bedrock", "github-copilot"}
    RERANK_FORMATS = {"cohere", "nvidia", "voyage", "deepinfra"}
    MODERATION_FORMATS = {"openai"}

    # Local providers declare their default endpoint in local.ts.
    local_text = open(os.path.join(cat_root, "local.ts"), encoding="utf-8").read()
    for m in re.finditer(r'\n  "?([a-z0-9-]+)"?:\s*\{\s*\n\s*id:\s*"([^"]+)"(.*?)\n  \},', local_text, re.S):
        local = re.search(r'localDefault:\s*"([^"]+)"', m.group(3))
        if not local:
            continue
        pid = m.group(2)
        chat.setdefault(pid, dict(id=pid, format="openai", base="", executor="",
                                  auth_header="", auth_type="", alias="", models=[]))
        chat[pid]["base"] = chat[pid].get("base") or local.group(1).rstrip("/")
        chat[pid]["format"] = chat[pid].get("format") or "openai"
        chat[pid]["auth_header"] = chat[pid].get("auth_header") or "none"

    rows = []
    media_ids = {pid for (_kind, pid) in media}
    specialty_ids = set(embedding) | set(rerank) | set(moderation) | set(ocr) | set(upscale)
    for pid in sorted(set(names) | set(chat) | set(audio) | set(search) | media_ids | specialty_ids):
        r = chat.get(pid, {})
        a = audio.get(pid, {})
        s = search.get(pid, {})
        n = names.get(pid, {})
        fmt = r.get("format") or ""
        typ = NATIVE.get(pid) or FORMAT_TYPE.get(fmt) or "openai"

        base = r.get("base") or ""
        auth_header = r.get("auth_header") or ""
        auth_type = r.get("auth_type") or ""
        models = list(r.get("models") or [])
        executor = r.get("executor") or ""

        if s:
            typ = "search"
            base = s["base"]
            auth_type = s["auth_type"] or "apikey"
            auth_header = s["auth_header"] or "bearer"
            executor = "search"
        elif a and not r:
            typ = "audio"
            base = a["base"]
            auth_type = a["auth_type"] or "apikey"
            auth_header = a["auth_header"] or "bearer"
            executor = "audio"
            models = a["models"]
        elif a and r:
            # Chat provider that also serves audio; audio routing uses the
            # same credential and the audio registry's endpoint.
            executor = (executor + "+audio").strip("+")
            for model in a["models"]:
                if model not in models:
                    models.append(model)

        img = media.get(("image", pid))
        vid = media.get(("video", pid))
        mus = media.get(("music", pid))
        ocr_row = ocr.get(pid)
        up = upscale.get(pid)
        emb = embedding.get(pid)
        rkr = rerank.get(pid)
        mod = moderation.get(pid)
        chat_usable = base.startswith("http://") or base.startswith("https://")
        # A provider with a chat registry entry or a native adapter is never
        # media-only: native adapters (antigravity, kiro, codex, ...) carry
        # their own endpoints and legitimately have no HTTP base URL.
        media_only = not r and not s and not a and pid not in NATIVE
        if media_only and not chat_usable:
            if vid:
                typ = "video"
                base = vid["base"]
                auth_header = vid["auth_header"] or auth_header
                auth_type = vid["auth_type"] or auth_type
                executor = vid["format"]
                models = list(vid["models"])
            elif img:
                typ = "image"
                base = img["base"]
                auth_header = img["auth_header"] or auth_header
                auth_type = img["auth_type"] or auth_type
                executor = img["format"]
                models = list(img["models"])

        # Providers that exist only in a non-chat registry are reachable
        # through that family's endpoint. Music and upscale providers usually
        # also serve chat; OCR resource providers (Azure DI, Vertex DeepSeek)
        # only exist here.
        if media_only and not chat_usable and not img and not vid:
            if ocr_row and ocr_row["format"]:
                typ, base, executor, models = "ocr", ocr_row["base"], "ocr", list(ocr_row["models"])
                auth_header, auth_type = ocr_row["auth_header"], ocr_row["auth_type"]
            elif up and up["format"]:
                typ, base, executor, models = "upscale", up["base"], "upscale", list(up["models"])
                auth_header, auth_type = up["auth_header"], up["auth_type"]
            elif mus and mus["format"]:
                typ, base, executor, models = "music", mus["base"], "music", list(mus["models"])
                auth_header, auth_type = mus["auth_header"], mus["auth_type"]
        if media_only and not chat_usable and not img and not vid and not ocr_row and not up and not mus:
            if mod:
                typ, base, executor, models = "moderation", mod["base"], "moderation", list(mod["models"])
                auth_header, auth_type = mod["auth_header"], mod["auth_type"]
            elif rkr:
                typ, base, executor, models = "rerank", rkr["base"], "rerank", list(rkr["models"])
                auth_header, auth_type = rkr["auth_header"], rkr["auth_type"]
            elif emb:
                typ, base, executor, models = "embedding", emb["base"], "embedding", list(emb["models"])
                auth_header, auth_type = emb["auth_header"], emb["auth_type"]

        for extra in (img, vid, mus, ocr_row, up):
            if extra:
                for model in extra["models"]:
                    if model not in models:
                        models.append(model)

        if pid in SPECIAL:
            typ = SPECIAL[pid]["type"]
            base = SPECIAL[pid]["base"]
            auth_header = SPECIAL[pid]["auth"]

        # OpenAI-compatible providers upstream runs through its default
        # executor. They are executable even when upstream itself has no
        # fixed endpoint; a "needs_base" row requires the caller to supply it.
        profile = OPENAI_PROFILES.get(pid)
        if profile:
            typ = profile.get("type", "openai")
            if profile.get("base"):
                base = profile["base"]
            elif profile.get("needs_base"):
                # No fixed endpoint exists in upstream either; any registry
                # template URL is not a callable base.
                base = ""
            auth_header = profile.get("auth", auth_header or "bearer")
            auth_type = auth_type or "apikey"

        # Web-session providers use the browser-session adapter. Detect them by
        # cookie auth OR by the presence of a dedicated web executor, since a
        # few web providers authenticate with a bearer token/cookie header but
        # still expose a private browser endpoint (e.g. deepseek-web).
        web_exec = executor.endswith("-web") or executor.endswith("-web-codex") or \
            executor in ("chatplayground", "lmarena", "notrack-web", "tinycms-web")
        if (auth_header.lower() == "cookie" or web_exec) and typ not in NATIVE.values():
            typ = "web-cookie"

        if typ == "openai" and not (base.startswith("http://") or base.startswith("https://")):
            typ = "unsupported"
        if profile:
            # Applied after the endpoint check: a needs_base row has no fixed
            # URL but is still a real OpenAI-compatible executor once configured.
            typ = profile.get("type", "openai")

        http_base = base.startswith("http://") or base.startswith("https://")
        executable_types = {"openai", "mistral", "anthropic", "openai-responses",
                            "web-cookie", "audio", "search", "stdio", "ws", "fetch"}
        if typ == "image":
            compatible = http_base and bool(img) and img["format"] in IMAGE_FORMATS
        elif typ == "video":
            compatible = http_base and bool(vid) and vid["format"] in VIDEO_FORMATS
        elif typ == "moderation":
            compatible = http_base and bool(mod) and mod["format"] in MODERATION_FORMATS
        elif typ == "rerank":
            compatible = http_base and bool(rkr) and rkr["format"] in RERANK_FORMATS
        elif typ == "embedding":
            compatible = http_base and bool(emb) and emb["format"] in EMBEDDING_FORMATS
        elif typ in NATIVE.values():
            compatible = True
        elif typ in executable_types and (http_base or typ in ("audio", "search", "stdio", "ws")):
            compatible = True
        else:
            compatible = False
            if typ in ("openai", "mistral", "anthropic", "openai-responses", "gemini"):
                typ = "unsupported"
        if profile:
            # upstream executes these through its default OpenAI-compatible
            # executor; the generated entry mirrors that with the same base URL,
            # auth header and path normalizer. A needs_base row is executable
            # once the caller configures its endpoint, exactly like upstream.
            typ = profile.get("type", "openai")
            compatible = True
            if profile.get("format"):
                fmt = profile["format"]

        # Non-chat media families execute independently of the chat row.
        music_ok = bool(mus and mus["format"] in MUSIC_FORMATS and
                        mus["base"].startswith(("http://", "https://")))
        ocr_ok = bool(ocr_row and ocr_row["format"] in OCR_FORMATS and
                      (ocr_row["base"].startswith(("http://", "https://")) or
                       ocr_row["format"] in OCR_CONFIGURED_BASE))
        upscale_ok = bool(up and up["format"] in UPSCALE_FORMATS and
                          up["base"].startswith(("http://", "https://")))
        compatible = compatible or music_ok or ocr_ok or upscale_ok
        # A provider whose only reachable endpoint is a media family is typed
        # for that family instead of being advertised as unsupported.
        if typ == "unsupported" and not base and (music_ok or ocr_ok or upscale_ok):
            if music_ok:
                typ = "music"
            elif ocr_ok:
                typ = "ocr"
            else:
                typ = "upscale"

        credential = credential_kind(auth_type, auth_header, base)
        if (auth_type or "apikey") == "apikey" and credential == "none" and pid != "aihorde":
            credential = "api_key"
        if credential in ("none", "") and not base:
            credential = {
                "oauth": "oauth", "web-cookie": "cookie", "local": "no-auth",
                "no-auth": "none", "cloud-agent": "oauth",
            }.get(n.get("category") or "", "api_key")
        if not compatible and typ == "unsupported" and credential == "api_key":
            credential = "api_key"

        rows.append(dict(
            id=pid, name=n.get("name") or s.get("name") or pid.replace("-", " ").title(),
            type=typ,
            category=n.get("category") or ("search" if s else "audio" if a and not r
                                           else "image" if typ == "image"
                                           else "video" if typ == "video"
                                           else "local" if "localhost" in base else "gateway"),
            base=base, auth_type=auth_type or ("none" if auth_header == "none" else "apikey"),
            auth_header=auth_header or ("bearer" if compatible else ""),
            alias=r.get("alias") or "", website=n.get("website") or "",
            description=n.get("hint") or "", free=n.get("free", False),
            compatible=compatible, models=models[:40], executor=executor,
                        credential=credential,
            api_kind=(profile or {}).get("kind", ""),
            needs_base=bool((profile or {}).get("needs_base")),
            unsupported_reason=UNSUPPORTED_REASONS.get(pid, ""),
            audio_url=(a.get("base") or ""), audio_format=(a.get("format") or ""),
            image_url=(img.get("base") if img else ""),
            image_status=(img.get("status") if img else ""),
            image_pro=(img.get("pro") if img else ""),
            image_format=(img.get("format") if img else ""),
            video_url=(vid.get("base") if vid else ""),
            video_status=(vid.get("status") if vid else ""),
            video_format=(vid.get("format") if vid else ""),
            embedding_url=(emb.get("base") if emb else ""),
            embedding_auth=(emb.get("auth_header") if emb else ""),
            embedding_auth_type=(emb.get("auth_type") if emb else ""),
            embedding_format=(emb.get("format") if emb else ""),
            embedding_models=(emb.get("models") if emb else []),
            rerank_url=(rkr.get("base") if rkr else ""),
            rerank_auth=(rkr.get("auth_header") if rkr else ""),
            rerank_auth_type=(rkr.get("auth_type") if rkr else ""),
            rerank_format=(rkr.get("format") if rkr else ""),
            rerank_models=(rkr.get("models") if rkr else []),
            moderation_url=(mod.get("base") if mod else ""),
            moderation_auth=(mod.get("auth_header") if mod else ""),
            moderation_auth_type=(mod.get("auth_type") if mod else ""),
            moderation_format=(mod.get("format") if mod else ""),
            moderation_models=(mod.get("models") if mod else []),
            headers=(r.get("headers") or {}),
            music_url=(mus.get("base") if mus else ""),
            music_status=(mus.get("status") if mus else ""),
            music_format=(mus.get("format") if mus else ""),
            music_models=(mus.get("models") if mus else []),
            ocr_url=(ocr_row.get("base") if ocr_row else ""),
            ocr_auth=(ocr_row.get("auth_header") if ocr_row else ""),
            ocr_auth_type=(ocr_row.get("auth_type") if ocr_row else ""),
            ocr_format=(ocr_row.get("format") if ocr_row else ""),
            ocr_models=(ocr_row.get("models") if ocr_row else []),
            upscale_url=(up.get("base") if up else ""),
            upscale_format=(up.get("format") if up else ""),
            upscale_models=(up.get("models") if up else []),
        ))

    # Transport profiles also cover rows that upstream only registers through
    # its executor map: the adapter exists, so the row is executable on that
    # transport rather than an unsupported gateway.
    for row in rows:
        profile = OPENAI_PROFILES.get(row["id"])
        if profile and profile.get("type") in ("stdio", "ws", "fetch", "systemone"):
            row["type"] = profile["type"]
            row["base"] = profile.get("base") or row["base"]
            row["auth_header"] = profile.get("auth", row["auth_header"])
            row["compatible"] = True
            row["unsupported_reason"] = ""

    lines = [
        "package catalog",
        "",
        "// Code generated from the upstream provider, audio and search registries.",
        "// DO NOT EDIT MANUALLY. Regenerate with scripts/gen_provider_catalog.py.",
        "",
        "var ProviderRegistry = []CatalogEntry{",
    ]

    def quote(value):
        return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", " ").replace("\t", " ")

    current = None
    for r in rows:
        if r["category"] != current:
            current = r["category"]
            lines.append("\t// ─── %s ─────────────────────────────────────────────" % current)
        desc = (r["description"] or "").strip()
        if len(desc) > 220:
            desc = desc[:217] + "..."
        models = r["models"][:40]
        models_text = ""
        if models:
            models_text = ",\n\t\tModels: []string{" + ", ".join(
                '"%s"' % quote(m) for m in models) + "}"
        lines.append("\t{")
        lines.append('\t\tID: "%s",' % quote(r["id"]))
        lines.append('\t\tName: "%s",' % quote(r["name"]))
        lines.append('\t\tType: "%s",' % quote(r["type"]))
        lines.append('\t\tCategory: "%s",' % quote(r["category"]))
        if r["base"]:
            lines.append('\t\tBaseURL: "%s",' % quote(r["base"]))
        lines.append('\t\tAuthType: "%s",' % quote(r["auth_type"] or "apikey"))
        if r["auth_header"]:
            lines.append('\t\tAuthHeader: "%s",' % quote(r["auth_header"]))
        if r["alias"]:
            lines.append('\t\tAlias: "%s",' % quote(r["alias"]))
        if r["website"]:
            clean_site = re.sub(r"\?(?:utm_source|aff)=omniroute", "", r["website"])
            lines.append('\t\tWebsite: "%s",' % quote(clean_site))
        if r["executor"]:
            lines.append('\t\tExecutor: "%s",' % quote(r["executor"]))
        if r["api_kind"]:
            lines.append('\t\tAPIKind: "%s",' % quote(r["api_kind"]))
        if r["needs_base"]:
            lines.append("\t\tNeedsBaseURL: true,")
        if r["unsupported_reason"]:
            lines.append('\t\tUnsupportedReason: "%s",' % quote(r["unsupported_reason"]))
        if r["audio_url"]:
            lines.append('\t\tAudioBaseURL: "%s",' % quote(r["audio_url"]))
        if r["audio_format"]:
            lines.append('\t\tAudioFormat: "%s",' % quote(r["audio_format"]))
        if r["image_url"]:
            lines.append('\t\tImageBaseURL: "%s",' % quote(r["image_url"]))
        if r["image_status"]:
            lines.append('\t\tImageStatusURL: "%s",' % quote(r["image_status"]))
        if r["image_pro"]:
            lines.append('\t\tImageProURL: "%s",' % quote(r["image_pro"]))
        if r["image_format"]:
            lines.append('\t\tImageFormat: "%s",' % quote(r["image_format"]))
        if r["video_url"]:
            lines.append('\t\tVideoBaseURL: "%s",' % quote(r["video_url"]))
        if r["video_status"]:
            lines.append('\t\tVideoStatusURL: "%s",' % quote(r["video_status"]))
        if r["video_format"]:
            lines.append('\t\tVideoFormat: "%s",' % quote(r["video_format"]))
        for family, key in (("Embedding", "embedding"), ("Rerank", "rerank"), ("Moderation", "moderation")):
            if r[key + "_url"]:
                lines.append('\t\t%sBaseURL: "%s",' % (family, quote(r[key + "_url"])))
            if r[key + "_auth"]:
                lines.append('\t\t%sAuthHeader: "%s",' % (family, quote(r[key + "_auth"])))
            if r[key + "_auth_type"]:
                lines.append('\t\t%sAuthType: "%s",' % (family, quote(r[key + "_auth_type"])))
            if r[key + "_format"]:
                lines.append('\t\t%sFormat: "%s",' % (family, quote(r[key + "_format"])))
            if r[key + "_models"]:
                lines.append("\t\t%sModels: []string{%s}," % (family, ", ".join(
                    '"%s"' % quote(m) for m in r[key + "_models"][:40])))
        for family, key in (("Music", "music"), ("OCR", "ocr"), ("Upscale", "upscale")):
            if r[key + "_url"]:
                lines.append('\t\t%sBaseURL: "%s",' % (family, quote(r[key + "_url"])))
            if key == "music" and r["music_status"]:
                lines.append('\t\tMusicStatusURL: "%s",' % quote(r["music_status"]))
            if key == "ocr" and r["ocr_auth"]:
                lines.append('\t\tOCRAuthHeader: "%s",' % quote(r["ocr_auth"]))
            if key == "ocr" and r["ocr_auth_type"]:
                lines.append('\t\tOCRAuthType: "%s",' % quote(r["ocr_auth_type"]))
            if r[key + "_format"]:
                lines.append('\t\t%sFormat: "%s",' % (family, quote(r[key + "_format"])))
            if r[key + "_models"]:
                lines.append("\t\t%sModels: []string{%s}," % (family, ", ".join(
                    '"%s"' % quote(m) for m in r[key + "_models"][:40])))
        if r["headers"]:
            def clean_hdr(val):
                return val.replace("OmniRoute", "GoRoute").replace("omniroute", "goroute")
            rendered = ", ".join('"%s": "%s"' % (quote(k), quote(clean_hdr(v)))
                                 for k, v in sorted(r["headers"].items()))
            lines.append("\t\tHeaders: map[string]string{%s}," % rendered)
        if r["credential"]:
            lines.append('\t\tCredential: "%s",' % quote(r["credential"]))
        if r["free"]:
            lines.append("\t\tFree: true,")
        lines.append("\t\tCompatible: %s," % ("true" if r["compatible"] else "false"))
        if desc:
            clean_desc = re.sub(r"OmniRoute(?='s|\b)", "GoRoute", desc)
            lines.append('\t\tDescription: "%s",' % quote(clean_desc))
        lines.append('\t\tFormat: "%s"%s,' % (quote(r["type"]), models_text))
        lines.append("\t},")
    lines.append("}")

    with open(OUT, "w", encoding="utf-8") as fh:
        fh.write("\n".join(lines) + "\n")

    # Keep the generated file gofmt-clean so a fresh run is byte-identical to
    # the checked-in catalog.
    gofmt = shutil.which("gofmt")
    if gofmt:
        subprocess.run([gofmt, "-w", OUT], check=False)

    print("wrote", OUT)
    print("entries:", len(rows), "executable:", sum(1 for r in rows if r["compatible"]))
    print(Counter(r["type"] for r in rows).most_common())
    print("credentials:", Counter(r["credential"] for r in rows if not r["compatible"]).most_common())


if __name__ == "__main__":
    main()
