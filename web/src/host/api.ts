// Calls to the ParallelPreview server as the signed-in user, through the shell's platformRequest
// (it adds the user's token and renews it once when it has expired).
import { platformRequest, type PlatformRequestOptions, type PlatformResponse } from '../shell';

/** The signed-in user's token is on this device (the shell keeps it in localStorage under accessToken). */
export function isLoggedIn(): boolean {
  try { return !!localStorage.getItem('accessToken'); } catch { return false; }
}

export type PlatformRequest = PlatformRequestOptions;
export type { PlatformResponse };

/** HTTP errors do not throw (look at ok and status); a request that never reaches the server throws as is. */
export function apiRequest<T>(request: PlatformRequest): Promise<PlatformResponse<T>> {
  return platformRequest<T>(request);
}
