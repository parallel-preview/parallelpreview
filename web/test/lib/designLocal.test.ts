// Marking a design final or deleting it shows on this device right away: final takes effect on tap and reverts only if it can't be sent; when the AI draws
// a new version the server wins (the new version is not final); a design leaves the list only after the delete succeeds.
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Design } from '../../src/api/types';

const h = vi.hoisted(() => ({ setDesignFinal: vi.fn(), deleteDesign: vi.fn() }));
vi.mock('../../src/api/client', () => ({ api: { setDesignFinal: h.setDesignFinal, deleteDesign: h.deleteDesign } }));

const { deleteDesign, isDesignFinal, setDesignFinal, useDesignLocal } = await import('../../src/lib/designLocal');

const version = (v: number, final = false): Design =>
  ({ id: `dsn_${v}`, designId: 'dsg_a', topic: '首頁', version: v, note: '', createdAt: '2026-10-26T00:00:00Z', images: [], final });

afterEach(() => {
  useDesignLocal.setState({ final: {}, deleted: {} });
  h.setDesignFinal.mockReset(); h.deleteDesign.mockReset();
});

describe('design final and delete on this device', () => {
  it('follows the server unless this device just changed that version', () => {
    expect(isDesignFinal(version(2), {})).toBe(false);
    expect(isDesignFinal(version(2, true), {})).toBe(true);
    expect(isDesignFinal(version(2), { dsg_a: { final: true, version: 2 } })).toBe(true);
    expect(isDesignFinal(version(2, true), { dsg_a: { final: false, version: 2 } })).toBe(false);
    // The AI drew a new version: this device changed the older one, so the server wins
    expect(isDesignFinal(version(3), { dsg_a: { final: true, version: 2 } })).toBe(false);
  });

  it('marks it final right away and tells the server the version on screen', async () => {
    h.setDesignFinal.mockResolvedValue({ final: true });
    const sent = setDesignFinal('member', version(2), true);
    expect(useDesignLocal.getState().final).toEqual({ dsg_a: { final: true, version: 2 } });
    expect(h.setDesignFinal).toHaveBeenCalledWith('member', 'dsg_a', true, 2);
    await sent;
    expect(useDesignLocal.getState().final).toEqual({ dsg_a: { final: true, version: 2 } });
  });

  it('goes back and rejects when the server could not be told', async () => {
    h.setDesignFinal.mockRejectedValue(new Error('offline'));
    await expect(setDesignFinal('member', version(2), true)).rejects.toThrow('offline');
    expect(useDesignLocal.getState().final).toEqual({});
  });

  it('drops a design from the list only after the server deleted it', async () => {
    h.deleteDesign.mockRejectedValueOnce(new Error('offline'));
    await expect(deleteDesign('member', 'dsg_a')).rejects.toThrow('offline');
    expect(useDesignLocal.getState().deleted).toEqual({});
    h.deleteDesign.mockResolvedValueOnce({ ok: true });
    await deleteDesign('member', 'dsg_a');
    expect(useDesignLocal.getState().deleted).toEqual({ dsg_a: true });
  });
});
