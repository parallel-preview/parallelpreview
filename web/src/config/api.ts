import { getAppInfo, shellConfig } from '../shell';
import { isReviewAccessToken } from '../lib/reviewAccess';
// Where the server is and which addresses are this app's own come from the shell (shell/index.ts ShellConfig).
export const ENVIRONMENT: string = shellConfig.environment;
export const API_ORIGIN: string = shellConfig.apiOrigin;
export const WS_ORIGIN = (API_ORIGIN || (typeof location !== 'undefined' ? location.origin : '')).replace(/^http/, 'ws');
// Hosts whose review and design links open in this app; the first is the canonical one.
export const APP_HOSTS: readonly string[] = shellConfig.appHosts;
export const isAppLinkHost = (host: string): boolean => APP_HOSTS.includes(host.toLowerCase());
// Only a base for new URL() when parsing paths inside the app: any of the hosts behaves the same.
export const APP_URL_BASE = `https://${APP_HOSTS[0]}`;
// The web app's own address: return URLs (payments, sign-in) must be under it.
export const APP_ORIGIN: string = shellConfig.appOrigin;
export const APP_VERSION: string = getAppInfo().version || '';
export const endpoints = {
  authProviders: `${API_ORIGIN}/v1/auth/providers`,
  authMe: `${API_ORIGIN}/v1/auth/me`,
  authLanguage: `${API_ORIGIN}/v1/auth/me/language`,
  transcriptionToken: `${API_ORIGIN}/v1/transcription/token`,
  transcriptionWs: (token: string) => `${WS_ORIGIN}/v1/transcription?${isReviewAccessToken(token) ? 'r' : 't'}=${encodeURIComponent(token)}`,
  aiComplete: `${API_ORIGIN}/v1/ai/complete`,
  usageEvents: `${API_ORIGIN}/v1/usage/events`,
  credits: `${API_ORIGIN}/v1/credits`,
  creditTransactions: `${API_ORIGIN}/v1/credits/transactions`,
  billingCatalog: `${API_ORIGIN}/v1/billing/catalog`,
  billingSubscription: `${API_ORIGIN}/v1/billing/subscription`,
  billingSubscriptionQuote: `${API_ORIGIN}/v1/billing/subscription/quote`,
  billingSubscriptionChange: `${API_ORIGIN}/v1/billing/subscription/change`,
  billingCheckout: `${API_ORIGIN}/v1/billing/checkout`,
  billingPortal: `${API_ORIGIN}/v1/billing/portal`,
  billingAutoTopup: `${API_ORIGIN}/v1/billing/auto-topup`,
  takeovers: `${API_ORIGIN}/v1/takeovers`,
  takeoversWs: `${WS_ORIGIN}/v1/takeovers`,
  takeoverReturn: (id: string) => `${API_ORIGIN}/v1/takeovers/${encodeURIComponent(id)}/return`,
  pushDevices: `${API_ORIGIN}/v1/push-devices`,
  // Suggestions (same as the host app): send, my suggestions, reply badge
  suggestions: `${API_ORIGIN}/v1/suggestions`,
  suggestionsUnread: `${API_ORIGIN}/v1/suggestions/unread`,
  suggestionsSeen: `${API_ORIGIN}/v1/suggestions/seen`,
  // Rating rewards (same as the host app): task list, claim, record that the rating prompt was skipped automatically
  rewards: `${API_ORIGIN}/v1/rewards`,
  reviewPrompted: `${API_ORIGIN}/v1/rewards/review/prompted`,
  pushDevicesUnregister: `${API_ORIGIN}/v1/push-devices/unregister`,
  // Account-wide secrets: list names, PUT to add or change a value, DELETE to remove
  secrets: `${API_ORIGIN}/v1/secrets`,
  secret: (name: string) => `${API_ORIGIN}/v1/secrets/${encodeURIComponent(name)}`,
  boxes: `${API_ORIGIN}/v1/boxes`,
  box: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}`,
  boxExec: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/exec`,
  boxMessages: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/messages`,
  boxRunning: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/running`,
  boxEvents: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/events`,
  boxMedia: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/media`,
  boxViewToken: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/view-token`,
  boxTakeover: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/takeover`,
  boxWake: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/wake`,
  boxWakeAhead: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/wake-ahead`,
  // Wake all boxes: POST starts a run (wakes every box waiting for you, checks the handover pages open, pushes a notification when all are ready); GET is the account's latest run
  reviewWake: `${API_ORIGIN}/v1/reviews/wake`,
  // Stop the run in progress: boxes not yet woken aren't, woken ones stay up for review, no notification
  reviewWakeStop: `${API_ORIGIN}/v1/reviews/wake/stop`,
  boxReviewDone: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/review/done`,
  // Send out for testing: GET the latest one with each tester's polished points, PUT to send or change settings, DELETE to close; under testers: accept, paid, raw report, claim points, leave account
  boxPublish: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/publish`,
  publishTester: (id: string, testerId: string, action: 'decision' | 'paid' | 'reports' | 'claim' | 'account') =>
    `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/publish/testers/${encodeURIComponent(testerId)}/${action}`,
  // Review twin: how far it got on that version and what it picked (review names the handover; defaults to the one waiting), that the person has the points in front of them, sending the ticked ones to the AI; the account's switch and the rules it learned
  boxTwin: (id: string, reviewId?: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/twin${reviewId ? `?review=${encodeURIComponent(reviewId)}` : ''}`,
  boxTwinSeen: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/twin/seen`,
  boxTwinSend: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/twin/send`,
  twin: `${API_ORIGIN}/v1/twin`,
  twinRule: (id: string) => `${API_ORIGIN}/v1/twin/rules/${encodeURIComponent(id)}`,
  // Drafts: every version linked to this box (newest first); the latest version of each of the account's designs
  boxDesigns: (id: string) => `${API_ORIGIN}/v1/boxes/${encodeURIComponent(id)}/designs`,
  // The home page reads only designs not yet final
  openDesigns: `${API_ORIGIN}/v1/designs?status=open`,
  // One design (dsg_ id): GET returns all its versions (newest first), DELETE deletes every version, reports go to /reports under it
  design: (designId: string) => `${API_ORIGIN}/v1/designs/${encodeURIComponent(designId)}`,
  designFinal: (designId: string) => `${API_ORIGIN}/v1/designs/${encodeURIComponent(designId)}/final`,
  // People's reports on this design (every version), newest first, in the same format as a box's messages: the draft section's human rounds and delivery status
  designMessages: (designId: string) => `${API_ORIGIN}/v1/designs/${encodeURIComponent(designId)}/messages`,
  // Voice feedback from signed-out people on a design page: exchange for a one-minute voice token (charged to the account that drew it)
  designTranscriptionToken: (designId: string) => `${API_ORIGIN}/v1/designs/${encodeURIComponent(designId)}/transcription/token`,
  // Live thumbnail: ?v= is a short-lived view-only token; watch=1 doesn't put the box into takeover
  boxWatchWs: (boxId: string, viewToken: string, scale: number, fps: number) =>
    `${WS_ORIGIN}/v1/boxes/${encodeURIComponent(boxId)}/screencast?${isReviewAccessToken(viewToken) ? 'r' : 'v'}=${encodeURIComponent(viewToken)}&watch=1&scale=${scale}&fps=${fps}`,
  // Takeover needs an operable screen: fps is raised to the box's maximum of 10 (default 5); on slow links the box drops old frames to slow down automatically
  boxScreencastWs: (boxId: string, token: string, codec: 'mjpeg' | 'h264' = 'mjpeg') =>
    `${WS_ORIGIN}/v1/boxes/${encodeURIComponent(boxId)}/screencast?${isReviewAccessToken(token) ? 'r' : 't'}=${encodeURIComponent(token)}&fps=10${codec === 'h264' ? '&codec=h264' : ''}`,
  boxInputWs: (boxId: string, token: string) =>
    `${WS_ORIGIN}/v1/boxes/${encodeURIComponent(boxId)}/input?${isReviewAccessToken(token) ? 'r' : 't'}=${encodeURIComponent(token)}`,
  oauthRequest: (id: string) => `${API_ORIGIN}/v1/oauth/requests/${encodeURIComponent(id)}`,
  oauthApprove: (id: string) => `${API_ORIGIN}/v1/oauth/requests/${encodeURIComponent(id)}/approve`,
  oauthConnect: (id: string) => `${API_ORIGIN}/v1/oauth/requests/${encodeURIComponent(id)}/connect`,
  oauthDeny: (id: string) => `${API_ORIGIN}/v1/oauth/requests/${encodeURIComponent(id)}/deny`,
};
