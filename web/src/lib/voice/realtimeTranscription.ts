import { reportError } from '../clientLog';

// Problems while recording or turning speech into text go to the console, where the app's own log collection (if it has
// one) picks them up.
export function logVoiceIssue(message: string): void {
  reportError(message);
}
