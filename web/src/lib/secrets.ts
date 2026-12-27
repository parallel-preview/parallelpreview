// Client-side checks for Secrets, matching control (SecretNameRe and the 64 KB limit in SetSecret).
// The client blocks obviously invalid input; errors from the server after sending are shown as-is.

export const SECRET_NAME_RE = /^[A-Z][A-Z0-9_]{0,127}$/;
export const SECRET_VALUE_MAX_BYTES = 64 << 10;

export function isValidSecretName(name: string): boolean {
  return SECRET_NAME_RE.test(name);
}

// control counts UTF-8 bytes (Go's len(string)), so a CJK character counts as 3.
export function secretValueTooLarge(value: string): boolean {
  return new TextEncoder().encode(value).length > SECRET_VALUE_MAX_BYTES;
}
