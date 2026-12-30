// Sign-in methods. Google and Apple go native in the phone shell; on other platforms they redirect through the server like GitHub.
export type AuthProvider = 'github' | 'google' | 'apple';

export interface SessionUser {
  /** GitHub login; empty for people without a linked GitHub account (signed in only with Apple, Google or an access code). */
  login: string;
  name: string;
  avatarUrl: string;
  tenantId: string;
  /** Email masked by the server (first 2 characters + xxxxx + last 2). The real email never reaches the front end. */
  emailMasked: string;
  /** Which sign-in method was used this time (the provider on return); absent for access-code sign-in and older servers. */
  provider?: AuthProvider;
}

export interface Session {
  token: string;
  expiresAt: string;
  user: SessionUser;
}

export type Plan = 'free' | 'pro' | 'max';

export interface Credits {
  balance: number;
  buckets: {
    onetime: number;
    plan: number;
    purchased: number;
  };
  plan: Plan;
  planResetsAt: string | null;
  /** When the balance reached zero; when set, boxes are stopped and no new box can be opened. */
  exhaustedAt: string | null;
}

// Matches the server's usage_events.kind.
export type UsageKind =
  | 'box_runtime_microvm'
  | 'box_runtime_spot'
  | 'box_runtime_on_demand'
  | 'device_runtime_android'
  | 'device_runtime_ios'
  | 'box_egress'
  | 'log_write'
  | 'log_storage'
  | 'artifact_storage';

// The screen only lists credits: the server also returns usage quantity (quantity, unit), which the type leaves out.
export interface UsageEvent {
  id: number;
  /** Box id; empty for usage that doesn't belong to a box (artifact storage, logs). */
  box: string;
  kind: UsageKind | string;
  credits: number;
  at: string;
}

export type CreditTransactionType =
  | 'initial_grant'
  | 'plan_grant'
  | 'monthly_reset'
  | 'usage'
  | 'purchase'
  | 'refund'
  | 'adjustment'
  | 'review_reward';

export interface CreditTransaction {
  id: number;
  type: CreditTransactionType;
  credits_amount: number;
  balance_after: number;
  created_at: string;
}

export type PaidPlan = 'pro' | 'max';
export type BillingCycle = 'monthly' | 'annual';

export interface CatalogPlan {
  id: string;
  plan: PaidPlan;
  billing_cycle: BillingCycle;
  price_usd: number;
  monthly_credits: number;
  /** Id in the member-center catalog (billing is handled by the member center): the shell's subscription page picks plans by it; may be absent */
  member_center_id?: string;
}

export interface CatalogPackage {
  id: string;
  credits: number;
  price_usd: number;
  /** Id in the member-center catalog (same as CatalogPlan.member_center_id); may be absent */
  member_center_id?: string;
}

export interface BillingCatalog {
  plans: CatalogPlan[];
  packages: CatalogPackage[];
  livemode: boolean;
}

export type SubscriptionStatus = 'active' | 'past_due' | 'canceled' | 'paused' | 'incomplete';

export interface Subscription {
  stripe_subscription_id: string;
  plan_id: string;
  plan: PaidPlan;
  billing_cycle: BillingCycle;
  status: SubscriptionStatus;
  current_period_start: string;
  current_period_end: string;
  cancel_at_period_end: boolean;
  canceled_at: string | null;
}

/** A plan change scheduled for the end of the current period. */
export interface ScheduledChange {
  plan_id: PaidPlan;
  interval: BillingCycle;
  effective_at: string;
}

export interface BillingSubscription {
  plan: Plan;
  subscription: Subscription | null;
  has_customer: boolean;
  scheduled_change: ScheduledChange | null;
}

/** A plan change request: plan_id is pro or max, interval is monthly or annual. */
export interface PlanChangeRequest {
  plan_id: PaidPlan;
  interval: BillingCycle;
}

export interface PlanChangeQuote {
  direction: 'upgrade' | 'downgrade' | 'interval_change';
  effective: 'immediate' | 'period_end';
  /** End of the current period for period_end; null for immediate. */
  effective_at: string | null;
  /** For immediate, the difference charged now (smallest currency unit, cents for USD, may be 0); null for period_end. */
  amount_due: number | null;
  currency: string | null;
  /** The currently scheduled change this one would replace. */
  scheduled_change: ScheduledChange | null;
}

export type PlanChangeResult =
  | { status: 'changed' }
  /** The server only includes invoice_url when Stripe returned the latest invoice. */
  | { status: 'requires_action'; invoice_url?: string }
  | { status: 'scheduled'; effective_at: string };

export interface AutoTopupSettings {
  enabled: boolean;
  threshold_credits: number;
  package_id: string;
  has_card: boolean;
  card_brand: string;
  card_last4: string;
  last_charge_at: string | null;
  daily_count: number;
  last_error: string;
}

export type CheckoutRequest =
  | { purpose: 'plan'; id: string; success_url: string; cancel_url: string }
  | { purpose: 'package'; id: string; success_url: string; cancel_url: string }
  | { purpose: 'auto_topup_setup'; id: string; threshold_credits: number; success_url: string; cancel_url: string };

export type TakeoverStatus = 'waiting' | 'active' | 'returned' | 'expired';

export interface Takeover {
  id: string;
  boxId: string;
  note: string;
  // true when the person pressed take over in the app; false when the agent asked for it with sandbox_takeover
  byHuman: boolean;
  requestedAt: string;
  expiresAt: string;
  status: TakeoverStatus;
  takeoverUrl: string;
  viewers: number;
}

// archived: removed by the idle rule but the cold snapshot remains (until archivedUntil); opening it restores the same box from the snapshot
export type BoxStatus = 'spare' | 'claimed' | 'ready' | 'takeover' | 'frozen' | 'archived' | 'stopping' | 'terminated' | 'interrupted';

export interface BoxInfo {
  id: string;
  status: BoxStatus;
  sceneUrl: string;
}

export interface ScreenInfo {
  width: number;
  height: number;
}

export type ScreencastServerMessage =
  | { type: 'hello'; box: BoxInfo; takeover: Takeover | null; viewers: number; screen: ScreenInfo; codec?: 'mjpeg' | 'h264'; source?: 'screen' | 'device'; press?: boolean }
  | { type: 'status'; box?: BoxInfo; takeover?: Takeover | null; viewers?: number; screen?: ScreenInfo }
  | { type: 'takeover_returned'; takeoverId: string }
  | { type: 'box_stopped' }
  | { type: 'box_frozen' }
  | { type: 'pong' }
  // Whether the focused element in the box accepts typing (the focus seen by the box's input method): during a phone takeover the
  // soft keyboard opens and closes accordingly. Sent only on change.
  | { type: 'ime'; editable: boolean }
  // While the box is frozen (or just woke and its phone is still coming back), the server wakes it over this connection and
  // reports progress every two seconds (see WakeProgress);
  // reason is what kind of host it is waiting for when there is no room (no_room, host_starting, no_capable_host).
  | ({ type: 'waking'; reason?: string } & WakeProgress)
  // no_credits: the box owner is out of credits, so it can't be woken (the connection then closes with 4404).
  | { type: 'error'; code: 'unauthorized' | 'expired' | 'gone' | 'no_credits' | string; message?: string };

// ReviewWakeRound: one round of "wake all boxes" (the round of POST / GET /v1/reviews/wake on the server). boxes are the boxes
// waiting for you when it was pressed (across every product tab); ready are those awake and ready to review; failed maps boxes
// that couldn't be woken or no longer need waking to a reason
// (stopped: stopped, closed: handover closed, credits: out of credits, timeout: took too long). done / total are the button's "n/total":
// total only counts what you still need to review this round (it drops as boxes stop, get reviewed or closed); done is how many of those have a result.
// doneAt is when every box has a result or you pressed stop; empty while still running.
export interface ReviewWakeRound {
  id: string;
  boxes: string[];
  ready: string[];
  failed: Record<string, string>;
  done: number;
  total: number;
  startedAt: string;
  doneAt?: string;
  holdUntil: string;
}

// WakeProgress: how far a box opened by a person has woken (the body of a 202 from POST /v1/boxes/:id/wake). phase is box
// (the box is still frozen and thawing) or phone (the box is awake and its frozen phone is still coming back; phone says which
// platform). No phase once awake.
export interface WakeProgress {
  status: string;
  phase?: 'box' | 'phone';
  phone?: 'ios' | 'android' | string;
  // What the server is doing with the box while phase is box: freezing (it was just going to sleep; its memory is being saved and it wakes right after),
  // thawing (resuming where it was), moving (being copied to another host, minutes), restoring (archived, coming back from its cold snapshot, a minute or two)
  doing?: 'freezing' | 'thawing' | 'moving' | 'restoring';
}

export type InputMessage =
  | { kind: 'move'; nx: number; ny: number }
  | { kind: 'click'; nx: number; ny: number; button: 1 | 2 | 3 }
  // Press and release (only boxes whose hello includes press understand them): moves in between are drags; holding still is a long press.
  | { kind: 'down'; nx: number; ny: number; button: 1 | 2 | 3 }
  | { kind: 'up'; nx: number; ny: number; button: 1 | 2 | 3 }
  | { kind: 'wheel'; nx: number; ny: number; dy: number }
  | { kind: 'key'; key: string; modifiers?: Array<'Control' | 'Alt' | 'Shift' | 'Meta'> }
  | { kind: 'text'; text: string }
  // The size of the taker's own screen (CSS pixels): the box's screen is resized to match and restored after handing back.
  // Boxes with a phone attached ignore it.
  | { kind: 'screen'; w: number; h: number };

export type TakeoversServerMessage =
  | { type: 'snapshot'; takeovers: Takeover[] }
  | { type: 'takeover_requested'; takeover: Takeover }
  | { type: 'takeover_updated'; takeover: Takeover }
  | { type: 'takeover_returned'; id: string }
  | { type: 'takeover_expired'; id: string }
  | { type: 'pong' }
  | { type: 'error'; code: string; message?: string };

export interface BoxEvent {
  at: string;
  target?: string;
  note?: string;
  kind: 'exec' | 'build' | 'sync' | 'wire' | 'shot' | 'device' | 'start' | 'stop' | 'takeover' | 'return' | 'say' | string;
  // Raw content (command, directory, service name, message, description); the app builds the sentence in the user's language
  summary: string;
  actor?: 'human' | string;
  // exec's background, build's reused, wire's box or external, shot's record (a recording)
  detail?: string;
  ms?: number;
  ok: boolean;
  // This step's recordings and screenshots: exec is usually [recording, screenshot at the end of the step] (the screenshot doubles
  // as the video poster), sometimes only a screenshot;
  // shot is one screenshot; a recording (detail record) is a video followed by screenshots of each self-test step. URLs are presigned,
  // valid for at least 1 hour; recordings are kept 7 days, screenshots 30 days
  media?: BoxMedia[];
  // How the self-test recording (detail record) was made: account, data, screen size, which version (written by the AI after recording stops)
  setup?: string;
}

// Screenshots in a self-test recording (lib/selfTest.ts) also carry atMs (position within that step's recording), note (what the
// AI did in this step; the title people read),
// width / height (pixel size of the screenshot), plus detail (one to three paragraphs) and looks (places to look, relative to the
// screenshot's width and height as 1) added after the AI reviewed the screenshot.
export type BoxMedia =
  | { kind: 'video'; url: string; durationSec?: number; bytes?: number }
  | { kind: 'image'; url: string; bytes?: number; atMs?: number; note?: string; width?: number; height?: number; detail?: string[]; looks?: MediaLook[] };

// MediaLook: one place to look at on a screenshot (green frame): x, y is the top-left corner and w, h the size, all relative to
// the screenshot's width and height as 1.
export interface MediaLook { x: number; y: number; w: number; h: number }

export type ScreenOrientation = 'portrait' | 'landscape';

// BoxWaiting: what the box is waiting for you to do. review: the AI handed over a version for you to use; takeover: the AI asked
// you to take over its screen (the AI waits until you hand it back).
// at is when it was handed over or when you were asked to take over.
export interface BoxWaiting {
  kind: 'review' | 'takeover';
  at: string;
}

export interface BoxSummary {
  orientation?: ScreenOrientation;
  id: string;
  name?: string;
  clientName?: string;
  // The AI conversation that opened the box (cubelv://session/<id>?agent=<id>): only for boxes opened by the host app's AI;
  // the box page and review page open it from their "back to conversation" link. Absent for older servers and for people who came
  // in through a share link
  originUrl?: string;
  status: string;
  statusReason?: string;
  startedFrom?: string;
  lifecycle: string;
  sceneUrl: string;
  // The URL to open when going in as a user: the first service marked web (equal to sceneUrl when it is the first declared service).
  // Only boxes where each web service has its own URL have it; otherwise only sceneUrl is used.
  webUrl?: string;
  takeoverUrl: string;
  size: number;
  createdAt: string;
  readyAt?: string;
  lastUsedAt?: string;
  // When a stopped box (only listed with ?all=1) ended: endedAt, or terminatedAt from older servers
  endedAt?: string;
  // How long an archived box's (status archived) cold snapshot is kept: opening it before then restores it
  archivedUntil?: string;
  terminatedAt?: string;
  lastEvent?: BoxEvent;
  repos?: string[];
  services?: { name: string; port: number; targetPort?: number; web?: boolean; url?: string }[];
  // The last screen captured before freezing; frozen boxes have no stream, so this keeps them from being blank
  posterUrl?: string;
  // The agent's handover (sandbox_review) still waiting for you: the content of that version on the card
  review?: BoxReview;
  // Only for testers who came in through a link sent out for testing: the reward and remaining spots (the top line of the tester page)
  publish?: PublishGuest;
  // What this box is waiting for you to do; absent if nothing. Whether and where the home page lists it depends on this (lib/boxTabs.ts).
  // Decided on the server, the same logic as MCP's sandbox_waiting
  waiting?: BoxWaiting;
  // When nothing is waiting for review, which round extra feedback attaches to: the round where feedback was sent and the AI is
  // still working (no new handover yet).
  // When present the input box stays open for more feedback, which goes back to the original conversation. May be absent
  feedbackReviewId?: string;
  // Whether the virtual screen currently has anything to show. False for boxes running builds or tests, which get no screen frame
  screenInUse?: boolean;
  // The purpose the agent wrote when opening the box: what to do and what counts as done. May be absent
  goal?: string;
  // Which product line the box belongs to (given by the AI when opening it, e.g. a product name): the home page's product tabs
  // group by it (lib/boxTabs.ts). Absent when not given or from older servers
  project?: string;
  // The AI's current relationship to this box; only live or frozen boxes have it, not stopped ones or older servers
  agent?: BoxAgent;
  // Whether the screen actually changed in the last 2 minutes (needs a recent boxd); false when the screen is on but still
  screenActive?: boolean;
  // How many steps from the last 7 days have recordings or screenshots; absent when 0
  mediaCount?: number;
  // The box can render replays recorded by product pages (feature replay-render) and the server accepts replay files: only then
  // does in-browser use record and send replay
  replayRender?: boolean;
  // Boxes on older images (boxd reports review-bar): the product page's /_sbx/review.js only looks at the URL fragment, so
  // in-browser use must append psbx-review to the product URL.
  // Newer images (review-hello) don't send it and wait for the "use it" page to greet them
  reviewBar?: boolean;
  vcpus?: number;
  memoryGb?: number;
  // How many drafts (topics) this box (that AI conversation) has drawn with the draft tool; absent if none
  designs?: { draft?: number };
  // Whether the AI's latest submission was a draft (draft) or a handover (sandbox_review, review). Absent for older servers and boxes without drafts
  stage?: BoxStage;
}

// How far the box has got, in development order: draft, then box (review).
export type BoxStage = 'draft' | 'review';

// One phone in a draft image (including the notes beneath it): pixel coordinates in the image, top-left is 0,0
export interface DesignPhoneRect { x: number; y: number; w: number; h: number }

export interface DesignImage {
  url: string;
  width: number;
  height: number;
  // The position of each phone in the image, left to right. Absent in older data
  phones?: DesignPhoneRect[];
}

// Design: one version submitted by the AI with the draft tool (id is dsn_; it is the reviewId of its reports).
// The same account and topic make one design (designId is dsg_), with version counting up from 1.
// A design belongs to the account and the AI conversation that drew it; a box is only an optional link: boxId is present only
// if the AI gave a box when drawing (the last one given), and the design survives the box stopping.
// Image urls are presigned (valid for at least 1 hour); 1 to 3 images per version.
export interface Design {
  id: string;
  designId: string;
  boxId?: string;
  boxName?: string;
  boxStatus?: string;
  // The linked box's product line: the home page puts the draft under this product's tab. Absent without a linked box, when the
  // box gave none, for other accounts, and from older servers
  project?: string;
  topic: string;
  version: number;
  // The AI's "what changed in this version"; not shown when empty
  note: string;
  createdAt: string;
  images: DesignImage[];
  // Final (designs.final_version on the server): not listed on the home page; a new version from the AI makes it not final again.
  // Absent for other accounts viewing through a link
  final?: boolean;
}

// DesignPageData: GET /v1/designs/<dsg_...>. A design page is readable by anyone with the link (no sign-in). owner means the
// viewer is the account that drew it:
// only that person can circle and report and see the linked box; others get versions without boxId / boxName / boxStatus.
export interface DesignPageData {
  designs: Design[];
  // Absent from older servers (which only returned the account's own designs)
  owner?: boolean;
}

// BoxAgentState: how long since the AI used this box, and whether its conversation is still open:
//   working: used within 10 minutes; away: unused for 10 minutes to 1 hour with the conversation still open (or unknown);
//   left: the conversation was closed without a handover; idle: unused for more than 1 hour.
export type BoxAgentState = 'working' | 'away' | 'left' | 'idle';

export interface BoxAgent {
  state: BoxAgentState;
  // How long since the AI used this box (seconds)
  idleSec: number;
}

// BoxReview is a handover from the agent: what it wrote, when it was handed over, and which product URL opening it goes to.
export interface BoxReview {
  id: string;
  what: string;
  url: string;
  // screen means this one is tried on the box's screen (phone app, desktop app): opening it goes straight to this box's screen
  // with input taken over,
  // without an external browser. Absent from older servers, treated as a web page.
  screen?: boolean;
  // What the product looked like at handover; empty if it couldn't be captured, leaving the card with text only
  shotUrl?: string;
  createdAt: string;
  // The status of this handover: waiting is still waiting for review. The account list only includes the waiting one; a handover
  // link includes the linked one, and a stopped box its last one.
  // Once someone sends a report or presses "Reviewed, passed" it is done; replaced by a newer one is superseded; the box closed
  // is cancelled. Absent from older servers, treated as waiting
  status?: 'waiting' | 'done' | 'superseded' | 'cancelled';
  // Closed by pressing "Reviewed, passed" (done without any report). May be absent
  passed?: boolean;
  // The no-sign-in URL for others to try this handover (the same one the AI got): only on the one still waiting; invalid once
  // reviewed, superseded or the box stops. May be absent
  shareUrl?: string;
  // Which AI conversation this handover's feedback returns to (the remote AI that posted a feedback card at handover): the review
  // page says where it goes before sending. May be absent
  conversation?: { client: string };
}

export interface BoxMessageImage {
  url: string;
}

// Who sent the report (recorded by the server on receipt, lib/reportSender.ts): a signed-in account, or a signed-out visitor using a link;
// twin: the points the review twin picked that the person ticked (lib/reviewTwin.ts)
export interface ReportFrom {
  kind: 'account' | 'guest' | 'twin';
  tenantId?: string;
  name?: string;
  guestId?: string;
}

export interface SentReport {
  id: string;
  reviewId?: string;
  text: string;
  // mark: what was circled on the draft (DraftMark in @parallelpreview/review/draft-canvas), drawn back onto that version
  notes: Array<{ id: string; text: string; image?: string; audio?: string; mark?: unknown; source?: { label?: string; seconds?: number; recordingId?: string } }>;
  // replay: the page structure recorded on the product page during in-browser use; the server asks the box to render it as video,
  // filled into video when done; replayVideo is the progress (absent = no rendering needed or already done).
  // videoHasAudio: the video rendered from replay already includes the audio, so no separate audio player is needed.
  // A transcript line with to: 'product' was said to the product, not to the AI.
  recordings: Array<{ id: string; video?: string; audio?: string; replay?: string; replayVideo?: 'pending' | 'failed'; videoHasAudio?: boolean; durationMs: number; transcript?: Array<{ startMs: number; endMs: number; text: string; to?: 'product' }> }>;
  files?: Record<string, { url: string; contentType: string }>;
  // Who sent it (recorded by the server on receipt): an account, a visitor or the review twin
  from?: ReportFrom;
}

export interface BoxMessage {
  at: string;
  sender: 'agent' | 'human';
  text: string;
  images: BoxMessageImage[];
  deliveredAt?: string | null;
  report?: SentReport;
}

// The account language: empty means not chosen yet (the app fills in the current interface language)
export type AccountLanguage = '' | 'en' | 'zh-Hant' | 'ja' | 'ko' | 'vi';

export interface Me {
  /** github_login is empty for accounts without a linked GitHub account */
  tenant: { id: string; github_login: string; language: AccountLanguage; screenOrientation?: '' | ScreenOrientation };
}

export interface RunningProc {
  pid: number;
  cpu: number;
  memMb: number;
  elapsed: string;
  cmd: string;
  dir?: string;
}

export interface BoxRunning {
  // The foreground commands the box reports as currently running, with the agent's note for that step; gone once finished
  foreground?: { note?: string; cmd: string; cwd?: string; startedAt: string; running: boolean }[];
  background: { bgId: string; note?: string; cmd: string; startedAt: string; running: boolean }[];
  top: RunningProc[];
  load1: number;
  cpus?: number;
  at: string;
}

// Account-wide secrets (GET /v1/secrets on the server): names and times only; a stored value can't be read back.
export interface SecretMeta {
  name: string;
  createdAt: string;
  updatedAt: string;
}

// One suggestion sent ("My suggestions"): attached images are short-lived URLs; replies may include compensation credits (into the top-up bucket).
export interface Suggestion {
  id: string;
  message: string;
  images: string[];
  createdAt: string;
  status: 'pending' | 'replied';
  reply: string;
  repliedAt: string | null;
  compCredits: number;
  replySeen: boolean;
}

// Task rewards. claimed is the backend's source of truth (still claimed if the same person switches accounts); the rating prompt
// uses it to tell whether they have rated.
export interface RewardTask {
  id: string;
  kind: string;
  points: number;
  once: boolean;
  claimed: boolean;
}

// ---- Sent out for testing ----

export type RewardKind = 'none' | 'points' | 'cash';
export type ReportMode = 'pick' | 'direct';

// Settings of the "send out for testing" card
export interface PublishSettings {
  humans: number;
  rewardKind: RewardKind;
  rewardAmount: number;
  ais: number;
  aiAuto: boolean;
  reportMode: ReportMode;
}

// The top line of the tester page
export interface PublishGuest {
  rewardKind: RewardKind;
  rewardAmount: number;
  slotsLeft: number;
}

// The box's latest test sent out. link only while open; humansDone are real people who sent a report, aisDone are AIs that finished testing
export interface Publish extends PublishSettings {
  id: string;
  link?: string;
  createdAt: string;
  closedAt?: string;
  humansDone: number;
  aisDone: number;
  aisTesting: number;
}

// One point the AI summarised: a captured frame and one thing to change; source is where it came from (ms in a recording, a circle, the AI's step)
export interface PublishFinding {
  id: string;
  text: string;
  imageUrl?: string;
  source: { kind?: 'recording' | 'note' | 'step'; atMs?: number; recordingId?: string; noteId?: string; step?: number };
}

export interface CashAccount {
  name: string;
  bank: string;
  number: string;
}

export interface PublishTester {
  id: string;
  kind: 'human' | 'ai';
  name: string;
  // Who the AI tester is (title, e.g. an office worker), what kind of person, and what they want to do
  persona?: { title?: string; who?: string; goal?: string; model?: string };
  reviewId: string;
  status: 'testing' | 'organizing' | 'ready' | 'failed';
  error?: string;
  decision?: 'accepted' | 'rejected';
  rewarded?: boolean;
  // Only for cash rewards that were accepted and not yet marked as paid
  account?: CashAccount;
  hasRaw: boolean;
  createdAt: string;
  findings: PublishFinding[];
  // How the AI tester tested this round (each step's frame, title, description) and which round; findings are from the latest round
  steps?: PublishStep[];
  round?: number;
}

export interface PublishStep {
  n: number;
  title: string;
  text: string;
  imageUrl?: string;
  width?: number;
  height?: number;
}

// Review twin: on every handover it uses the product as your persona, and the points it picks go into that version's "Your report"
export interface ReviewTwin {
  reviewId?: string;
  // none: not run for this version (turned off, or the handover isn't a web page)
  status: 'none' | 'testing' | 'ready' | 'failed';
  error?: string;
  findings: TwinFinding[];
}

export interface TwinFinding {
  id: string;
  step: number;
  text: string;
  imageUrl?: string;
  // What the person did with it: sent to the AI, or removed (left unticked); absent while undecided
  outcome?: 'sent' | 'removed';
}

// The review twin section in settings: the switch and the rules it learned (one per line, with the original words and source)
export interface TwinSettings {
  on: boolean;
  rules: TwinRule[];
}

export interface TwinRule {
  id: string;
  // try: how you go through a version; catch: what you send back; like: how you want things; pass: when you pass a version
  part: 'try' | 'catch' | 'like' | 'pass';
  text: string;
  sources: TwinSource[];
}

export interface TwinSource {
  // report: a report you sent in ParallelPreview; reply: something you typed in the conversation; removed: a point your
  // review twin raised that you deleted (where says so)
  kind: 'report' | 'reply' | 'removed';
  where?: string;
  quote: string;
  at?: string;
}

export interface PublishState {
  publish: Publish | null;
  testers: PublishTester[];
}
