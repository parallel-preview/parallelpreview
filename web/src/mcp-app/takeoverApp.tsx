import { StrictMode, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { I18nextProvider, useTranslation } from '../i18n/react';
import { App as McpApp, applyDocumentTheme, applyHostStyleVariables, type McpUiHostContext } from '@modelcontextprotocol/ext-apps';
import { TakeoverView } from '../components/takeover/TakeoverView';
import { APP_VERSION } from '../config/api';
import { i18n, publicPageLang, resolveAppLang } from '../i18n/config';
import { applyThemeMode } from '../lib/layout';
import { boxIdFromToolInput, takeoverTargetFromToolResult, type TakeoverTarget } from './toolResult';

let mcp: McpApp;

type Phase = 'connecting' | 'waiting' | 'lookup-failed' | 'cancelled';

function applyHostContext(context: McpUiHostContext | undefined): void {
  if (!context) return;
  if (context.theme) {
    applyDocumentTheme(context.theme);
    applyThemeMode(context.theme === 'dark' ? 'dark' : 'light');
  }
  if (context.styles?.variables) applyHostStyleVariables(context.styles.variables);
  if (context.locale && resolveAppLang(i18n.language) !== resolveAppLang(context.locale)) {
    void i18n.changeLanguage(resolveAppLang(context.locale));
  }
}

const PHASE_KEYS: Record<Phase, string> = {
  connecting: 'mcpConnecting',
  waiting: 'mcpWaitingForTool',
  'lookup-failed': 'mcpLookupFailed',
  cancelled: 'mcpCancelled',
};

function McpTakeoverRoot() {
  const { t } = useTranslation();
  const [target, setTarget] = useState<TakeoverTarget | null>(null);
  const [phase, setPhase] = useState<Phase>('connecting');

  useEffect(() => {
    let cancelled = false;
    const adopt = (found: TakeoverTarget | null) => {
      if (!found || cancelled) return;
      setTarget((current) => current ?? found);
    };
    const lookup = async (boxId: string) => {
      try {
        const result = await mcp.callServerTool({ name: 'sandbox_status', arguments: { id: boxId } });
        const found = takeoverTargetFromToolResult(result);
        if (found) adopt(found);
        else setPhase('lookup-failed');
      } catch (error) {
        console.error('[mcp-app] sandbox_status failed', error);
        setPhase('lookup-failed');
      }
    };
    const onInput = (params: Parameters<NonNullable<typeof mcp.ontoolinput>>[0]) => {
      const boxId = boxIdFromToolInput(params.arguments);
      if (boxId) void lookup(boxId);
    };
    const onResult = (result: Parameters<NonNullable<typeof mcp.ontoolresult>>[0]) => {
      adopt(takeoverTargetFromToolResult(result));
    };
    const onCancelled = () => {
      cancelled = true;
      setTarget(null);
      setPhase('cancelled');
    };
    const onContext = (context: McpUiHostContext) => applyHostContext(context);
    mcp.addEventListener('toolinput', onInput);
    mcp.addEventListener('toolresult', onResult);
    mcp.addEventListener('toolcancelled', onCancelled);
    mcp.addEventListener('hostcontextchanged', onContext);
    mcp.connect().then(() => {
      setPhase((current) => (current === 'connecting' ? 'waiting' : current));
      applyHostContext(mcp.getHostContext());
    }).catch((error) => {
      console.error('[mcp-app] connect failed', error);
    });
    return () => {
      mcp.removeEventListener('toolinput', onInput);
      mcp.removeEventListener('toolresult', onResult);
      mcp.removeEventListener('toolcancelled', onCancelled);
      mcp.removeEventListener('hostcontextchanged', onContext);
    };
  }, []);

  if (!target) {
    return (
      <div className="flex h-full min-h-[240px] items-center justify-center p-6 text-[13px] text-muted-foreground" data-testid="mcp-waiting" data-phase={phase}>
        {t(PHASE_KEYS[phase])}
      </div>
    );
  }

  return (
    <TakeoverView
      boxId={target.boxId}
      token={target.token}
      embedded
      onOpenFullPage={() => { void mcp.openLink({ url: target.takeoverUrl }); }}
    />
  );
}

/**
 * Mounts the takeover view an MCP Apps host (Claude, ChatGPT) shows for sandbox_takeover. The shell must be
 * configured first. The tool call blocks until the person hands the box back, so the box comes from the tool
 * input (sandbox_status through the host gives its takeover link); the tool result means it was handed back.
 */
export function startMcpTakeover(root: HTMLElement): void {
  // Until the host says its locale, use this device's language
  void i18n.changeLanguage(publicPageLang());
  mcp = new McpApp({ name: 'ParallelPreview takeover', version: APP_VERSION }, {}, { autoResize: false });
  root.style.height = '100vh';
  createRoot(root).render(
    <StrictMode>
      <I18nextProvider i18n={i18n}><McpTakeoverRoot /></I18nextProvider>
    </StrictMode>,
  );
}
