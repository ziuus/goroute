'use client';

import React, { useState } from 'react';
import {
  CheckCircle2,
  Copy,
  Check,
  ArrowRight,
  Plug,
  Terminal,
  Play,
  ChevronDown,
  ChevronUp,
} from 'lucide-react';

interface QuickStartProps {
  endpoint: string;
  providersCount: number;
  configuredAppsCount: number;
  trafficCount: number;
  sampleModel: string;
  onConnectProvider: () => void;
  onOpenApps: () => void;
  onOpenPlayground: () => void;
  onCopy: (text: string, label: string) => void;
}

type SnippetTab = 'curl' | 'openai' | 'claude';

export default function QuickStart({
  endpoint,
  providersCount,
  configuredAppsCount,
  trafficCount,
  sampleModel,
  onConnectProvider,
  onOpenApps,
  onOpenPlayground,
  onCopy,
}: QuickStartProps) {
  const [snippetTab, setSnippetTab] = useState<SnippetTab>('curl');
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [collapsed, setCollapsed] = useState(false);

  const step1Done = providersCount > 0;
  const step2Done = configuredAppsCount > 0;
  const step3Done = trafficCount > 0;
  const completedCount = Number(step1Done) + Number(step2Done) + Number(step3Done);
  const allDone = completedCount === 3;

  const baseNoV1 = endpoint.replace(/\/v1\/?$/, '');
  const modelId = sampleModel || 'auto';

  const snippets: Record<SnippetTab, { label: string; code: string }> = {
    curl: {
      label: 'cURL',
      code: `curl ${endpoint}/chat/completions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer goroute" \\
  -d '{"model":"${modelId}","messages":[{"role":"user","content":"Hello"}]}'`,
    },
    openai: {
      label: 'OpenAI SDK',
      code: `import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "${endpoint}",
  apiKey: "goroute",
});`,
    },
    claude: {
      label: 'Claude Code',
      code: `export ANTHROPIC_BASE_URL="${baseNoV1}"
export ANTHROPIC_API_KEY="goroute"
claude`,
    },
  };

  const handleCopy = (id: string, text: string, label: string) => {
    onCopy(text, label);
    setCopiedId(id);
    window.setTimeout(() => setCopiedId((prev) => (prev === id ? null : prev)), 1600);
  };

  return (
    <section
      aria-label="Quick start setup"
      className="liquid-card overflow-hidden p-5 sm:p-6"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <div className="flex items-center gap-2.5">
            <h2 className="text-base font-bold tracking-tight text-slate-900 dark:text-slate-100">
              {allDone ? 'Gateway Ready' : 'Get Started in 3 Steps'}
            </h2>
            <span
              className={`rounded-full px-2.5 py-0.5 font-mono text-[11px] font-semibold ${
                allDone
                  ? 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-400'
                  : 'bg-rose-500/10 text-rose-700 dark:text-rose-400'
              }`}
            >
              {completedCount}/3 done
            </span>
          </div>
          <p className="mt-1 text-xs text-slate-600 dark:text-slate-400">
            {allDone
              ? 'Your providers, apps, and live traffic are connected. Copy your local endpoint anytime.'
              : 'Connect a model provider, point your app at the local URL, and send your first test message.'}
          </p>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => handleCopy('endpoint', endpoint, 'Endpoint URL')}
            className="btn-interactive inline-flex items-center gap-2 rounded-xl border border-slate-200/90 bg-stone-50 px-3 py-1.5 font-mono text-xs text-slate-800 hover:border-rose-400 dark:border-slate-700 dark:bg-slate-800/80 dark:text-slate-200"
            title="Copy OpenAI-compatible base URL"
          >
            <span className="truncate max-w-[210px] sm:max-w-none">{endpoint}</span>
            {copiedId === 'endpoint' ? (
              <Check className="h-3.5 w-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" />
            ) : (
              <Copy className="h-3.5 w-3.5 shrink-0 text-slate-400" />
            )}
          </button>

          {allDone && (
            <button
              type="button"
              onClick={() => setCollapsed((v) => !v)}
              className="inline-flex h-8 w-8 items-center justify-center rounded-lg border border-slate-200 text-slate-500 hover:bg-stone-100 hover:text-slate-800 dark:border-slate-800 dark:text-slate-400 dark:hover:bg-slate-800 dark:hover:text-slate-200"
              aria-label={collapsed ? 'Expand quick start guide' : 'Collapse quick start guide'}
            >
              {collapsed ? <ChevronDown className="h-4 w-4" /> : <ChevronUp className="h-4 w-4" />}
            </button>
          )}
        </div>
      </div>

      {/* Progress track */}
      <div className="mt-4 h-1.5 w-full overflow-hidden rounded-full bg-stone-200/80 dark:bg-slate-800">
        <div
          className="h-full rounded-full bg-gradient-to-r from-rose-500 to-emerald-500 transition-all duration-500"
          style={{ width: `${Math.round((completedCount / 3) * 100)}%` }}
        />
      </div>

      {!collapsed && (
        <div className="mt-5 grid grid-cols-1 gap-4 lg:grid-cols-12">
          {/* 3-step interactive rail */}
          <div className="space-y-2.5 lg:col-span-7">
            <button
              type="button"
              onClick={onConnectProvider}
              className={`group flex w-full items-center justify-between gap-3 rounded-xl border p-3.5 text-left transition ${
                step1Done
                  ? 'border-emerald-500/25 bg-emerald-50/50 hover:border-emerald-500/50 dark:bg-emerald-950/20'
                  : 'border-rose-500/40 bg-rose-50/50 hover:border-rose-500 dark:bg-rose-950/20'
              }`}
            >
              <div className="flex items-center gap-3 min-w-0">
                <div
                  className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg ${
                    step1Done
                      ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
                      : 'bg-rose-600 text-white'
                  }`}
                >
                  {step1Done ? <CheckCircle2 className="h-4 w-4" /> : <Plug className="h-4 w-4" />}
                </div>
                <div className="min-w-0">
                  <div className="text-xs font-bold text-slate-900 dark:text-slate-100">
                    1. Add a provider
                  </div>
                  <div className="text-[11px] text-slate-600 dark:text-slate-400">
                    {step1Done
                      ? `${providersCount} provider${providersCount === 1 ? '' : 's'} connected — add more anytime.`
                      : 'Paste an API key, sign in with OAuth, or connect Ollama locally.'}
                  </div>
                </div>
              </div>
              <span className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-white/90 px-2.5 py-1 text-[11px] font-semibold text-slate-800 shadow-2xs group-hover:text-rose-600 dark:bg-slate-900 dark:text-slate-200 dark:group-hover:text-rose-400">
                {step1Done ? 'Add more' : 'Connect'}
                <ArrowRight className="h-3 w-3 transition-transform group-hover:translate-x-0.5" />
              </span>
            </button>

            <button
              type="button"
              onClick={onOpenApps}
              className={`group flex w-full items-center justify-between gap-3 rounded-xl border p-3.5 text-left transition ${
                step2Done
                  ? 'border-emerald-500/25 bg-emerald-50/50 hover:border-emerald-500/50 dark:bg-emerald-950/20'
                  : 'border-slate-200 bg-stone-50/70 hover:border-rose-400 dark:border-slate-800 dark:bg-slate-800/40'
              }`}
            >
              <div className="flex items-center gap-3 min-w-0">
                <div
                  className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg ${
                    step2Done
                      ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
                      : 'bg-slate-200/80 text-slate-700 dark:bg-slate-700 dark:text-slate-200'
                  }`}
                >
                  {step2Done ? <CheckCircle2 className="h-4 w-4" /> : <Terminal className="h-4 w-4" />}
                </div>
                <div className="min-w-0">
                  <div className="text-xs font-bold text-slate-900 dark:text-slate-100">
                    2. Connect your apps
                  </div>
                  <div className="text-[11px] text-slate-600 dark:text-slate-400">
                    {step2Done
                      ? `${configuredAppsCount} local app${configuredAppsCount === 1 ? '' : 's'} configured to route through GoRoute.`
                      : 'One-click setup for Claude Code, Cursor, Cline, Codex, and more.'}
                  </div>
                </div>
              </div>
              <span className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-white/90 px-2.5 py-1 text-[11px] font-semibold text-slate-800 shadow-2xs group-hover:text-rose-600 dark:bg-slate-900 dark:text-slate-200 dark:group-hover:text-rose-400">
                {step2Done ? 'Manage' : 'Setup'}
                <ArrowRight className="h-3 w-3 transition-transform group-hover:translate-x-0.5" />
              </span>
            </button>

            <button
              type="button"
              onClick={onOpenPlayground}
              className={`group flex w-full items-center justify-between gap-3 rounded-xl border p-3.5 text-left transition ${
                step3Done
                  ? 'border-emerald-500/25 bg-emerald-50/50 hover:border-emerald-500/50 dark:bg-emerald-950/20'
                  : 'border-slate-200 bg-stone-50/70 hover:border-rose-400 dark:border-slate-800 dark:bg-slate-800/40'
              }`}
            >
              <div className="flex items-center gap-3 min-w-0">
                <div
                  className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg ${
                    step3Done
                      ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
                      : 'bg-slate-200/80 text-slate-700 dark:bg-slate-700 dark:text-slate-200'
                  }`}
                >
                  {step3Done ? <CheckCircle2 className="h-4 w-4" /> : <Play className="h-4 w-4" />}
                </div>
                <div className="min-w-0">
                  <div className="text-xs font-bold text-slate-900 dark:text-slate-100">
                    3. Send a test message
                  </div>
                  <div className="text-[11px] text-slate-600 dark:text-slate-400">
                    {step3Done
                      ? `${trafficCount} recent request${trafficCount === 1 ? '' : 's'} logged — test any model in Playground.`
                      : 'Try a live prompt in Playground to verify your setup end to end.'}
                  </div>
                </div>
              </div>
              <span className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-white/90 px-2.5 py-1 text-[11px] font-semibold text-slate-800 shadow-2xs group-hover:text-rose-600 dark:bg-slate-900 dark:text-slate-200 dark:group-hover:text-rose-400">
                Open
                <ArrowRight className="h-3 w-3 transition-transform group-hover:translate-x-0.5" />
              </span>
            </button>
          </div>

          {/* Copyable quick-use snippet panel */}
          <div className="flex flex-col rounded-xl border border-slate-200/90 bg-slate-950 p-3.5 text-slate-100 lg:col-span-5">
            <div className="flex items-center justify-between gap-2 pb-2.5 border-b border-slate-800">
              <div className="flex items-center gap-1">
                {(Object.keys(snippets) as SnippetTab[]).map((tab) => (
                  <button
                    key={tab}
                    type="button"
                    onClick={() => setSnippetTab(tab)}
                    className={`rounded-md px-2 py-1 text-[11px] font-semibold transition ${
                      snippetTab === tab
                        ? 'bg-rose-600 text-white'
                        : 'text-slate-400 hover:bg-slate-800 hover:text-slate-200'
                    }`}
                  >
                    {snippets[tab].label}
                  </button>
                ))}
              </div>
              <button
                type="button"
                onClick={() =>
                  handleCopy(snippetTab, snippets[snippetTab].code, `${snippets[snippetTab].label} snippet`)
                }
                className="inline-flex items-center gap-1 rounded-md border border-slate-700 bg-slate-900 px-2 py-1 text-[11px] font-semibold text-slate-200 hover:border-rose-500 hover:text-white"
              >
                {copiedId === snippetTab ? (
                  <>
                    <Check className="h-3 w-3 text-emerald-400" />
                    <span>Copied</span>
                  </>
                ) : (
                  <>
                    <Copy className="h-3 w-3" />
                    <span>Copy</span>
                  </>
                )}
              </button>
            </div>
            <pre className="mt-2.5 flex-1 overflow-x-auto font-mono text-[11px] leading-relaxed text-slate-200">
              <code>{snippets[snippetTab].code}</code>
            </pre>
          </div>
        </div>
      )}
    </section>
  );
}
