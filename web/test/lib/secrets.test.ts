import { describe, expect, it } from 'vitest';
import { SECRET_VALUE_MAX_BYTES, isValidSecretName, secretValueTooLarge } from '../../src/lib/secrets';

describe('secret names', () => {
  it('uppercase letters, digits and _, starting with a letter', () => {
    expect(isValidSecretName('GITHUB_TOKEN')).toBe(true);
    expect(isValidSecretName('A')).toBe(true);
    expect(isValidSecretName('PSBX_LOG_WRITE_KEY2')).toBe(true);
  });

  it('rejects lowercase, a leading digit or _, spaces and hyphens', () => {
    for (const name of ['', 'github_token', '1TOKEN', '_TOKEN', 'MY TOKEN', 'MY-TOKEN', 'TOKEN ']) {
      expect(isValidSecretName(name)).toBe(false);
    }
  });

  it('at most 128 characters, same as control', () => {
    expect(isValidSecretName(`A${'B'.repeat(127)}`)).toBe(true);
    expect(isValidSecretName(`A${'B'.repeat(128)}`)).toBe(false);
  });
});

describe('secret value size', () => {
  it('up to 64 KB is fine, one byte more is not', () => {
    expect(secretValueTooLarge('x'.repeat(SECRET_VALUE_MAX_BYTES))).toBe(false);
    expect(secretValueTooLarge('x'.repeat(SECRET_VALUE_MAX_BYTES + 1))).toBe(true);
  });

  it('counts UTF-8 bytes, so a CJK character counts as 3', () => {
    const chars = Math.floor(SECRET_VALUE_MAX_BYTES / 3);
    expect(secretValueTooLarge('密'.repeat(chars))).toBe(false);
    expect(secretValueTooLarge('密'.repeat(chars + 1))).toBe(true);
  });
});
