import { describe, expect, it } from 'vitest';
import type { BoxSummary, Design } from '../../src/api/types';
import { boxUnits, designReportLabel, designTopics, readyTags, designUnitPath, initialUnit, stableImages, stageSteps, topicVersions } from '../../src/lib/designs';

const design = (id: string, topic: string, version: number, createdAt: string, images = 1): Design => ({
  id, designId: `dsg_${topic}`, boxId: 'b1', topic, version, note: '', createdAt,
  images: Array.from({ length: images }, (_, i) => ({ url: `https://s3/${id}/${i}?sig=1`, width: 100, height: 80 })),
});
const box = (designs?: BoxSummary['designs']) => ({ id: 'b1', name: 'b1', status: 'ready', ...(designs ? { designs } : {}) }) as BoxSummary;

describe('boxUnits', () => {
  // The "draft / box" row appears only when the box has drafts; without drafts the row is absent and the page is just the box card
  it('has the draft and sandbox units only when the box has drafts', () => {
    expect(boxUnits(box({ draft: 2 }))).toEqual(['draft', 'sandbox']);
    expect(boxUnits(box({ draft: 0 }))).toEqual([]);
    expect(boxUnits(box({}))).toEqual([]);
    expect(boxUnits(box())).toEqual([]);
  });
});

describe('initialUnit', () => {
  const units = boxUnits(box({ draft: 1 }));

  it('opens the sandbox by default', () => {
    expect(initialUnit('', units)).toEqual({ unit: 'sandbox', topic: '' });
    expect(initialUnit('?t=abc', units)).toEqual({ unit: 'sandbox', topic: '' });
  });

  it('opens the draft and topic picked on the design page', () => {
    const path = designUnitPath('b1', '箱子頁 改版&v2');
    expect(path).toBe(`/box/b1?unit=draft&topic=${encodeURIComponent('箱子頁 改版&v2')}`);
    expect(initialUnit(path.slice(path.indexOf('?')), units)).toEqual({ unit: 'draft', topic: '箱子頁 改版&v2' });
  });

  it('falls back to the sandbox for unknown units and without the row', () => {
    expect(initialUnit('?unit=nonsense', units)).toEqual({ unit: 'sandbox', topic: '' });
    expect(initialUnit('?unit=draft&topic=x', [])).toEqual({ unit: 'sandbox', topic: '' });
  });
});

describe('readyTags', () => {
  // That tag row shows only what exists: no "All", box first and drafts after; when nothing is waiting for review the row is absent
  it('shows only the tags that have something, sandbox first', () => {
    expect(readyTags({ sandbox: 1, draft: 2 })).toEqual(['sandbox', 'draft']);
    expect(readyTags({ sandbox: 0, draft: 2 })).toEqual(['draft']);
    expect(readyTags({ sandbox: 2, draft: 0 })).toEqual(['sandbox']);
    expect(readyTags({ sandbox: 0, draft: 0 })).toEqual([]);
  });
});

describe('topics and versions', () => {
  const all = [
    design('d3', '箱子頁改版', 3, '2026-10-12T03:00:00Z'),
    design('d1', '箱子頁改版', 1, '2026-10-12T01:00:00Z'),
    design('r1', '提醒設定頁', 1, '2026-10-12T04:00:00Z'),
    design('d2', '箱子頁改版', 2, '2026-10-12T02:00:00Z'),
  ];

  it('lists the topics, most recently changed first', () => {
    expect(designTopics(all).map((t) => [t.topic, t.latest.id, t.count])).toEqual([
      ['提醒設定頁', 'r1', 1],
      ['箱子頁改版', 'd3', 3],
    ]);
  });

  it('orders versions v1 first for the chips', () => {
    expect(topicVersions(all, '箱子頁改版').map((d) => d.version)).toEqual([1, 2, 3]);
    expect(topicVersions(all, '預約流程')).toEqual([]);
  });
});

describe('stageSteps', () => {
  it('marks steps before the current one as past and after it as future', () => {
    expect(stageSteps('draft')).toEqual([
      { stage: 'draft', state: 'current' },
      { stage: 'review', state: 'future' },
    ]);
    expect(stageSteps('review')?.map((s) => s.state)).toEqual(['past', 'current']);
  });

  it('adds no line without a stage', () => {
    expect(stageSteps(undefined)).toBeNull();
    expect(stageSteps('mockup')).toBeNull();
  });
});

describe('stableImages', () => {
  it('keeps the first signed URL of a version so images do not reload every refresh', () => {
    const cache = new Map();
    const first = stableImages([design('d1', 't', 1, '2026-10-12T01:00:00Z')], cache, 0);
    const resigned = { ...design('d1', 't', 1, '2026-10-12T01:00:00Z'), images: [{ url: 'https://s3/d1/0?sig=2', width: 100, height: 80 }] };
    expect(stableImages([resigned], cache, 5_000)[0].images[0].url).toBe(first[0].images[0].url);
  });

  it('takes the new URL once the kept one is old, and forgets versions that are gone', () => {
    const cache = new Map();
    stableImages([design('d1', 't', 1, '2026-10-12T01:00:00Z')], cache, 0);
    const resigned = { ...design('d1', 't', 1, '2026-10-12T01:00:00Z'), images: [{ url: 'https://s3/d1/0?sig=2', width: 100, height: 80 }] };
    expect(stableImages([resigned], cache, 31 * 60_000)[0].images[0].url).toBe('https://s3/d1/0?sig=2');
    stableImages([], cache, 31 * 60_000);
    expect(cache.size).toBe(0);
  });
});

describe('designReportLabel', () => {
  const templates: Record<string, string> = {
    designReportSource: '草稿「{{topic}}」v{{version}}',
    designReportSourceImage: '{{label}} · {{n}}/{{total}}',
  };
  const t = (key: string, values: Record<string, unknown> = {}) => (templates[key] || key).replace(/\{\{(\w+)\}\}/g, (_, name: string) => String(values[name]));

  it('keeps the image number only when a version has several images', () => {
    expect(designReportLabel(t, design('d1', '預約流程', 1, '2026-10-13T01:00:00Z', 2), 1)).toBe('草稿「預約流程」v1 · 2/2');
    expect(designReportLabel(t, design('d1', '預約流程', 1, '2026-10-13T01:00:00Z', 1), 0)).toBe('草稿「預約流程」v1');
    expect(designReportLabel(t, design('d1', '預約流程', 2, '2026-10-13T01:00:00Z', 3))).toBe('草稿「預約流程」v2');
  });
});
