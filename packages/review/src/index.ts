// @parallelpreview/review — using a version and saying what is wrong with it: the recording bar,
// circling and writing on screenshots, the laser pointer, report drafts and joining recordings.
export { configureReviewHost, reviewHost } from './host';
export type { ReviewHost, ReviewHostConfig, ReviewUiHost, ReviewPlatformHost, ReviewVoiceHost } from './host';
export { pendingReloadReason } from './host/defaults';
export * from './voiceTypes';
export * from './ReportEditor';
export * from './ReviewControls';
export * from './VoiceActivityHint';
export * from './VoiceConsentDialog';
export * from './domShot';
export * from './firstFrame';
export * from './frameSize';
export * from './laser';
export * from './liveLine';
export * from './reportDrafts';
export * from './reportNoteEdit';
export * from './reportView';
export * from './reviewI18n';
export * from './reviewRecording';
export * from './reviewTake';
export * from './useReviewLaser';
export * from './useStopInBackground';
export * from './videoJoin';
export * from './voiceConsent';
export * from './replayCapture';
