import { updateMemberSession } from '../stores/authStore';
import { apiRequest } from '../host/api';
import { endpoints } from '../config/api';
import { isReviewAccessToken, reviewAccess, reviewAccessRefused } from '../lib/reviewAccess';
import { i18n } from '../i18n/config';
import type {
  ReviewTwin,
  TwinSettings,
  AutoTopupSettings,
  BillingCatalog,
  BillingSubscription,
  CheckoutRequest,
  CreditTransaction,
  CreditTransactionType,
  Credits,
  PlanChangeQuote,
  PlanChangeRequest,
  PlanChangeResult,
  Takeover,
  UsageEvent,
  WakeProgress,
  ReviewWakeRound,
  AccountLanguage,
  BoxEvent,
  BoxMessage,
  BoxRunning,
  BoxSummary,
  CashAccount,
  Design,
  DesignPageData,
  ScreenOrientation,
  Me,
  PublishSettings,
  PublishState,
  SentReport,
  RewardTask,
  SecretMeta,
  Suggestion,
} from './types';

export class ApiError extends Error {
  status: number;
  code: string;
  // The reason the server returned (e.g. for a 503 when waking has no room: no_room, host_starting, no_capable_host); empty if none
  reason: string;

  constructor(status: number, code: string, message: string, reason = '') {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.reason = reason;
  }
}

interface RequestOptions {
  method?: 'GET' | 'POST' | 'DELETE' | 'PUT';
  body?: unknown;
  form?: FormData;
  token?: string | null;
  signal?: AbortSignal;
  // APIs anyone with the link can read (design pages): reachable without signing in; with no token, call without identity
  open?: boolean;
}

// The server is unreachable (offline, timeout, connection dropped): the browser's message (Failed to fetch / Load failed) means
// nothing to people, so the screen shows ParallelPreview's own "connection failed".
// Aborted requests are rethrown as they are; HTTP errors with a server response don't count as this.
function connectionFailed(error: unknown) {
  return (error as Error)?.name === 'AbortError' ? error : new ApiError(0, 'network', i18n.t('authErrorNetwork'));
}

export async function request<T>(url: string, options: RequestOptions = {}): Promise<T> {
  const capability = options.token?.startsWith('v1.') || isReviewAccessToken(options.token) ? options.token : reviewAccess()?.token;
  // Public pages have no plugin host (the platform request apiRequest uses), and signed-out people viewing link-readable pages call directly too
  if (capability || (options.open && !options.token)) {
    let response;
    try {
      response = await fetch(url, {
        method: options.method || 'GET',
        headers: { ...(capability ? { Authorization: `Bearer ${capability}` } : {}), ...(!options.form && options.body !== undefined ? { 'Content-Type': 'application/json' } : {}) },
        body: options.form || (options.body === undefined ? undefined : JSON.stringify(options.body)),
        signal: options.signal,
        credentials: 'omit',
        referrerPolicy: 'no-referrer',
      });
    } catch (error) { throw connectionFailed(error); }
    if (response.status === 401 && capability) reviewAccessRefused(capability);
    let data;
    try { data = await response.json(); } catch { throw new ApiError(response.status, 'invalid_response', `HTTP ${response.status}`); }
    if (!response.ok) throw new ApiError(response.status, data.code || data.error || 'http_error', data.detail || data.message || data.error || `HTTP ${response.status}`, data.reason || '');
    return data as T;
  }
  let response;
  try {
    response = await apiRequest<T>({url, method:options.method || 'GET', body:options.body, form:options.form, signal:options.signal, anonymous:!options.token});
  } catch (error) {
    throw connectionFailed(error);
  }
  // The shared Electron/Web bridge returns raw response text; direct fetch
  // (uploads and AbortSignal requests) already returns a decoded object.
  const raw:unknown=response.data;
  let data:unknown=raw;
  if(typeof raw==='string') {try{data=raw?JSON.parse(raw):null;}catch{throw new ApiError(response.status,'invalid_response',i18n.t('apiInvalidResponse'));}}
  if (options.token) updateMemberSession();
  if (!response.ok) {
    const body = (data || {}) as {code?:string;error?:string;detail?:string;message?:string;reason?:string};
    throw new ApiError(response.status, body.code || body.error || 'http_error', body.detail || body.message || body.error || `HTTP ${response.status}`, body.reason || '');
  }
  return data as T;
}

export const api = {
  reviewBox: (token: string, id: string) => request<BoxSummary>(`${endpoints.box(id)}/review-access`, { token }),
  setScreenOrientation: (token: string, orientation: ScreenOrientation) => request<{orientation: ScreenOrientation}>(`${endpoints.authMe}/screen-orientation`, { method: 'PUT', token, body: { orientation } }),
  setBoxOrientation: (token: string, id: string, orientation: ScreenOrientation) => request<{orientation: ScreenOrientation}>(`${endpoints.box(id)}/orientation`, { method: 'PUT', token, body: { orientation } }),
  credits: (token: string) => request<Credits>(endpoints.credits, { token }),
  creditTransactions: (token: string, types: CreditTransactionType[], limit: number, before?: number) => {
    const params = new URLSearchParams({ types: types.join(','), limit: String(limit) });
    if (before) params.set('before', String(before));
    return request<{ transactions: CreditTransaction[] }>(`${endpoints.creditTransactions}?${params}`, { token });
  },
  usageEvents: (token: string, query: { since: string; until: string | null; limit: number }, signal?: AbortSignal) => {
    const params = new URLSearchParams({ since: query.since, limit: String(query.limit) });
    if (query.until) params.set('until', query.until);
    return request<{ since: string; until: string; events: UsageEvent[] }>(`${endpoints.usageEvents}?${params}`, { token, signal });
  },
  billingCatalog: () => request<BillingCatalog>(endpoints.billingCatalog),
  billingSubscription: (token: string) => request<BillingSubscription>(endpoints.billingSubscription, { token }),
  billingCheckout: (token: string, body: CheckoutRequest) =>
    request<{ url: string; session_id: string }>(endpoints.billingCheckout, { method: 'POST', body, token }),
  billingPortal: (token: string, returnUrl: string) =>
    request<{ url: string }>(endpoints.billingPortal, { method: 'POST', body: { returnUrl }, token }),
  billingChangeQuote: (token: string, body: PlanChangeRequest) =>
    request<PlanChangeQuote>(endpoints.billingSubscriptionQuote, { method: 'POST', body, token }),
  billingChange: (token: string, body: PlanChangeRequest) =>
    request<PlanChangeResult>(endpoints.billingSubscriptionChange, { method: 'POST', body, token }),
  cancelBillingChange: (token: string) =>
    request<{ ok: true }>(endpoints.billingSubscriptionChange, { method: 'DELETE', token }),
  autoTopup: (token: string) => request<AutoTopupSettings>(endpoints.billingAutoTopup, { token }),
  updateAutoTopup: (token: string, body: { enabled: boolean; threshold_credits: number; package_id: string }) =>
    request<AutoTopupSettings>(endpoints.billingAutoTopup, { method: 'PUT', body, token }),
  removeAutoTopupCard: (token: string) =>
    request<{ ok: true }>(endpoints.billingAutoTopup, { method: 'DELETE', token }),
  // Values are write-only: PUT with the same name replaces the value, GET returns only names and times
  listSecrets: (token: string) => request<{ secrets: SecretMeta[] }>(endpoints.secrets, { token }),
  putSecret: (token: string, name: string, value: string) =>
    request<{ ok: true; name: string }>(endpoints.secret(name), { method: 'PUT', body: { value }, token }),
  deleteSecret: (token: string, name: string) => request<{ ok: true }>(endpoints.secret(name), { method: 'DELETE', token }),
  // archived=1: also list archived boxes (the card shows archived; opening it restores from the cold snapshot); a server that
  // doesn't know this parameter returns only live boxes
  listBoxes: (token: string) => request<{ boxes: BoxSummary[] }>(`${endpoints.boxes}?archived=1`, { token }),
  // Includes stopped boxes (the 200 most recently opened): heavier than the usual list, only for device cleanup
  // (lib/deviceCleanup.ts), read once every six hours
  listAllBoxes: (token: string) => request<{ boxes: BoxSummary[] }>(`${endpoints.boxes}?all=1`, { token }),
  execBox: (token: string, id: string, cmd: string, timeoutSec = 120) =>
    request<{ stdout: string; stderr: string; exitCode: number; timedOut?: boolean }>(endpoints.boxExec(id), {
      method: 'POST',
      body: { cmd, timeoutSec },
      token,
    }),
  // guest: visitor id of someone who came in through a handover link; they can only read reports sent from this device (lib/reportSender.ts)
  boxMessages: (token: string, id: string, limit = 50, guest = '') =>
    request<{ messages: BoxMessage[] }>(`${endpoints.boxMessages(id)}?limit=${limit}${guest ? `&guest=${encodeURIComponent(guest)}` : ''}`, { token }),
  sendBoxMessage: (token: string, id: string, text: string, images: Blob[]) => {
    const form = new FormData();
    form.append('text', text);
    images.forEach((image, i) => form.append('image', image, `image-${i + 1}.jpg`));
    return request<{ ok: true }>(endpoints.boxMessages(id), { method: 'POST', form, token });
  },
  me: (token: string) => request<Me>(endpoints.authMe, { token }),
  listSuggestions: (token: string) =>
    request<{ suggestions: Suggestion[]; unread: number }>(endpoints.suggestions, { token }),
  submitSuggestion: (token: string, body: { message: string; images: Blob[]; source: string; appVersion: string }) => {
    const form = new FormData();
    form.append('message', body.message);
    body.images.forEach((image, i) => form.append('image', image, `image-${i + 1}.jpg`));
    form.append('source', body.source);
    form.append('appVersion', body.appVersion);
    return request<{ success: boolean; suggestion: Suggestion }>(endpoints.suggestions, { method: 'POST', form, token });
  },
  suggestionsUnread: (token: string) => request<{ unread: number }>(endpoints.suggestionsUnread, { token }),
  markSuggestionsSeen: (token: string) => request<{ ok: true }>(endpoints.suggestionsSeen, { method: 'POST', token }),
  rewards: (token: string) =>
    request<{ tasks: RewardTask[]; reviewPromptedAt: string | null }>(endpoints.rewards, { token }),
  markReviewPrompted: (token: string) =>
    request<{ reviewPromptedAt: string }>(endpoints.reviewPrompted, { method: 'POST', token }),
  // Sign-in methods: the response is untyped (unknown) and must be validated by the caller
  authProviders: (signal?: AbortSignal) => request<unknown>(endpoints.authProviders, { signal }),
  setLanguage: (token: string, language: Exclude<AccountLanguage, ''>) =>
    request<{ language: AccountLanguage }>(endpoints.authLanguage, { method: 'PUT', body: { language }, token }),
  transcriptionToken: (token: string) =>
    request<{ token: string; expiresAt: string }>(endpoints.transcriptionToken, { method: 'POST', token }),
  designTranscriptionToken: (designId: string) =>
    request<{ token: string; expiresAt: string }>(endpoints.designTranscriptionToken(designId), { method: 'POST', open: true }),
  // AI polish for voice input: the server only forwards system / user to the model and returns the model's text
  aiComplete: (token: string, body: { system: string; user: string; json: boolean }, signal?: AbortSignal) =>
    request<{ content: string }>(endpoints.aiComplete, { method: 'POST', body, token, signal }),
  boxRunning: (token: string, id: string) => request<BoxRunning>(endpoints.boxRunning(id), { token }),
  boxEvents: (token: string, id: string, limit = 50) =>
    request<{ events: BoxEvent[] }>(`${endpoints.boxEvents(id)}?limit=${limit}`, { token }),
  // Steps with a recording or screenshot, oldest first, at most 200 steps, only the last 7 days
  boxMedia: (token: string, id: string) => request<{ steps: BoxEvent[] }>(endpoints.boxMedia(id), { token }),
  boxDesigns: (token: string, id: string) => request<{ designs: Design[] }>(endpoints.boxDesigns(id), { token }),
  listOpenDesigns: (token: string) => request<{ designs: Design[] }>(endpoints.openDesigns, { token }),
  // Design pages are readable by anyone with the link: called even when signed out (empty token); only when signed in can it
  // tell whether this is the account that drew it (owner)
  design: (token: string, designId: string) => request<DesignPageData>(endpoints.design(designId), { token: token || null, open: true }),
  // Mark how far this design has been seen (the version on screen); delete every version of a design
  setDesignFinal: (token: string, designId: string, final: boolean, version: number) =>
    request<{ final: boolean }>(endpoints.designFinal(designId), { method: 'POST', body: { final, version }, token }),
  deleteDesign: (token: string, designId: string) => request<{ ok: true }>(endpoints.design(designId), { method: 'DELETE', token }),
  // People's reports on this design, in the same format as boxMessages: the account that drew it reads all of them, other accounts
  // read their own, and signed-out people with a visitor id (guest) read the ones sent from this device
  designMessages: (token: string, designId: string, limit = 50, guest = '') =>
    request<{ messages: BoxMessage[] }>(`${endpoints.designMessages(designId)}?limit=${limit}${guest ? `&guest=${encodeURIComponent(guest)}` : ''}`, { token: token || null, open: true }),
  boxViewToken: (token: string, id: string) =>
    request<{ token: string; expiresAt: string }>(endpoints.boxViewToken(id), { method: 'POST', token }),
  startTakeover: (token: string, id: string, note: string) =>
    request<{ takeover: Takeover }>(endpoints.boxTakeover(id), { method: 'POST', body: { note }, token }),
  // presence: a page with the box open checks in once a minute (lib/boxWake) and isn't counted as AI use; without it, it is a
  // plain wake, counted as one use.
  wakeBox: (token: string, id: string, presence = false) => request<WakeProgress>(endpoints.boxWake(id), { method: 'POST', token, body: presence ? { presence: true } : undefined }),
  // When the app opens, the frozen handovers at the top of the home page are woken first (lib/wakeAhead); not counted as use,
  // as someone viewing, or as the handover being opened. Servers without this route return 404
  wakeBoxAhead: (token: string, id: string) => request<WakeProgress>(endpoints.boxWakeAhead(id), { method: 'POST', token }),
  startReviewWake: (token: string) => request<{ round: ReviewWakeRound }>(endpoints.reviewWake, { method: 'POST', token }),
  reviewWakeStatus: (token: string) => request<{ round: ReviewWakeRound | null }>(endpoints.reviewWake, { token }),
  stopReviewWake: (token: string) => request<{ round: ReviewWakeRound | null }>(endpoints.reviewWakeStop, { method: 'POST', token }),
  finishReview: (token: string, id: string, reviewId?: string) => request<{ ok: true }>(endpoints.boxReviewDone(id), { method: 'POST', body: reviewId ? { reviewId } : {}, token }),
  stopBox: (token: string, id: string) => request<{ ok: true }>(endpoints.box(id), { method: 'DELETE', token }),
  publish: (token: string, id: string) => request<PublishState>(endpoints.boxPublish(id), { token }),
  sendOutPublish: (token: string, id: string, settings: PublishSettings) => request<PublishState>(endpoints.boxPublish(id), { method: 'PUT', body: settings, token }),
  decideTester: (token: string, id: string, testerId: string, accept: boolean) =>
    request<PublishState>(endpoints.publishTester(id, testerId, 'decision'), { method: 'POST', body: { accept }, token }),
  markTesterPaid: (token: string, id: string, testerId: string) => request<PublishState>(endpoints.publishTester(id, testerId, 'paid'), { method: 'POST', token }),
  testerReports: (token: string, id: string, testerId: string) => request<{ reports: SentReport[] }>(endpoints.publishTester(id, testerId, 'reports'), { token }),
  // Testers (with a link sent out for testing): the claim code received after sending a report, used to sign in to the host app
  // and claim points (account is the host app's sign-in token) and set up a cash account
  claimTesterPoints: (token: string, id: string, testerId: string, claim: string, account: string) =>
    request<{ ok: true }>(endpoints.publishTester(id, testerId, 'claim'), { method: 'POST', body: { claim, account }, token }),
  saveTesterAccount: (token: string, id: string, testerId: string, claim: string, account: CashAccount) =>
    request<{ ok: true }>(endpoints.publishTester(id, testerId, 'account'), { method: 'POST', body: { claim, ...account }, token }),
  reviewTwin: (token: string, id: string, reviewId?: string) => request<ReviewTwin>(endpoints.boxTwin(id, reviewId), { token }),
  seeTwin: (token: string, id: string, reviewId: string) => request<{ ok: true }>(endpoints.boxTwinSeen(id), { method: 'POST', body: { reviewId }, token }),
  sendTwin: (token: string, id: string, reviewId: string, points: string[]) =>
    request<{ reportId: string; receiptToken?: string }>(endpoints.boxTwinSend(id), { method: 'POST', body: { reviewId, points }, token }),
  twinSettings: (token: string) => request<TwinSettings>(endpoints.twin, { token }),
  setTwin: (token: string, on: boolean) => request<TwinSettings>(endpoints.twin, { method: 'PUT', body: { on }, token }),
  deleteTwinRule: (token: string, id: string) => request<TwinSettings>(endpoints.twinRule(id), { method: 'DELETE', token }),
  listTakeovers: (token: string) => request<{ takeovers: Takeover[] }>(endpoints.takeovers, { token }),
  // locale: this phone app's current language; push notifications pick their language from it (push_devices.locale on the server)
  registerPushDevice: (token: string, pushToken: string, platform: 'ios' | 'android', locale: string) =>
    request<{ ok: true }>(endpoints.pushDevices, { method: 'PUT', body: { token: pushToken, platform, locale }, token }),
  unregisterPushDevice: (token: string, pushToken: string) =>
    request<{ ok: true }>(endpoints.pushDevicesUnregister, { method: 'POST', body: { token: pushToken }, token }),
  returnTakeover: (bearer: string, takeoverId: string, note: string) =>
    request<{ ok: true; returnedAt: string }>(endpoints.takeoverReturn(takeoverId), {
      method: 'POST',
      body: { note },
      token: bearer,
    }),
  oauthRequest: (token: string, id: string) => request<{ clientName: string; redirectHost: string; scope: string; autoConnect?: boolean }>(endpoints.oauthRequest(id), { token }),
  oauthDecide: (token: string, id: string, allow: boolean) => request<{ redirect: string }>(allow ? endpoints.oauthApprove(id) : endpoints.oauthDeny(id), { method: 'POST', token }),
  oauthConnect: (token: string, id: string) => request<{ redirect: string }>(endpoints.oauthConnect(id), { method: 'POST', token }),
};
