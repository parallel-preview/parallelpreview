import { describe, expect, it } from 'vitest';
import { badgeAt, boardTiles, draftPages, fitView, keepInStage, markCrop, markOnStage, markPath, markPoints, pageOfMark, pageTiles, pointOnTile, readMark, tilesSize, zoomAt, type DraftBoard, type DraftMark, type DraftPoint } from './marks';

const boards: DraftBoard[] = [
    { url: 'a', width: 1000, height: 500, phones: [{ x: 100, y: 50, w: 300, h: 400 }, { x: 600, y: 50, w: 300, h: 400 }] },
    { url: 'b', width: 800, height: 600 },
];
const pages = draftPages(boards);
const mark = (points: DraftPoint[], kind: DraftMark['kind'] = 'circle', board = 0): DraftMark => ({ version: 'v1', board, kind, points });

describe('draft marks', () => {
    it('has one page per phone and a whole page for a board without phones', () => {
        expect(pages.map((page) => [page.board, page.rect.x, page.rect.w])).toEqual([[0, 100, 300], [0, 600, 300], [1, 0, 800]]);
        expect(draftPages([{ url: 'c', width: 100, height: 100, phones: [{ x: 80, y: 0, w: 50, h: 100 }, { x: 200, y: 0, w: 10, h: 10 }] }])).toEqual([{ board: 0, rect: { x: 80, y: 0, w: 20, h: 100 } }]);
    });

    it('lays every board side by side and one phone at a time from the origin', () => {
        const all = boardTiles(boards);
        expect(all.map((tile) => tile.x)).toEqual([0, 1072]);
        expect(tilesSize(all)).toEqual({ width: 1872, height: 600 });
        expect(tilesSize(pageTiles(pages[1]))).toEqual({ width: 300, height: 400 });
    });

    it('keeps the same mark in both views', () => {
        const view = { x: 10, y: 20, scale: 0.5 };
        const one = pageTiles(pages[1]);
        // The middle of the second phone is (750, 250) in the image
        const hit = pointOnTile(one, boards, view, { x: 10 + 75, y: 20 + 100 })!;
        expect(hit.point).toEqual([0.75, 0.5]);
        const circled = mark([hit.point]);
        expect(markOnStage(circled, one, boards, view)).toEqual({ x: 85, y: 120, w: 0, h: 0 });
        expect(markOnStage(circled, boardTiles(boards), boards, view)).toEqual({ x: 385, y: 145, w: 0, h: 0 });
        expect(markOnStage(circled, pageTiles(pages[0]), boards, view)).toBeNull();
        expect(pointOnTile(one, boards, view, { x: 0, y: 0 })).toBeNull();
        // Drawn past the edge: pulled back to it
        expect(pointOnTile(one, boards, view, { x: 9999, y: -9999 }, one[0])!.point).toEqual([0.9, 0.1]);
    });

    it('finds the page of a mark, the nearest phone when it is between two', () => {
        expect(pageOfMark(pages, boards, mark([[0.7, 0.5]]))).toBe(1);
        expect(pageOfMark(pages, boards, mark([[0.45, 0.5]]))).toBe(0);
        expect(pageOfMark(pages, boards, mark([[0.5, 0.5]], 'dot', 1))).toBe(2);
        expect(pageOfMark(pages, boards, mark([[0.5, 0.5]], 'dot', 9))).toBe(-1);
    });

    it('crops the phone and whatever the mark reaches outside of it', () => {
        expect(markCrop(mark([[0.2, 0.2], [0.3, 0.3]]), boards, pages)).toEqual({ x: 100, y: 50, w: 300, h: 400 });
        expect(markCrop(mark([[0.05, 0.2], [0.3, 0.3]]), boards, pages)).toEqual({ x: 20, y: 50, w: 380, h: 400 });
        expect(markCrop(mark([[0, 0.99], [0.3, 0.3]]), boards, pages)).toEqual({ x: 0, y: 50, w: 400, h: 450 });
    });

    it('fits a page whole and opens everything at a readable size', () => {
        const page = fitView('page', { width: 300, height: 400 }, { width: 390, height: 224 });
        expect(page.scale).toBeCloseTo(0.5);
        expect(page.x).toBeCloseTo(120);
        // On a phone: portrait fills the width, landscape fills the height, both from the top left
        expect(fitView('page', { width: 600, height: 1400 }, { width: 390, height: 500 }, true)).toMatchObject({ scale: 374 / 600, x: 8, y: 8 });
        expect(fitView('page', { width: 1300, height: 800 }, { width: 390, height: 500 }, true)).toMatchObject({ scale: 484 / 800, x: 8, y: 8 });
        expect(fitView('page', { width: 600, height: 1400 }, { width: 800, height: 900 }, true).scale).toBeCloseTo(520 / 600);
        expect(fitView('all', { width: 9000, height: 600 }, { width: 1000, height: 700 })).toMatchObject({ scale: 0.4, x: 24 });
        expect(fitView('all', { width: 500, height: 600 }, { width: 1000, height: 700 }).scale).toBe(0.8);
        expect(fitView('all', { width: 0, height: 0 }, { width: 0, height: 0 })).toEqual({ x: 0, y: 0, scale: 1 });
    });

    it('zooms around the pointer and cannot be dragged out of sight', () => {
        const zoomed = zoomAt({ x: 100, y: 50, scale: 1 }, 2, { x: 200, y: 150 });
        expect(zoomed).toEqual({ x: 0, y: -50, scale: 2 });
        expect(zoomAt(zoomed, 99, { x: 0, y: 0 }).scale).toBe(3);
        expect(keepInStage({ x: 5000, y: -5000, scale: 1 }, { width: 300, height: 400 }, { width: 390, height: 600 })).toEqual({ x: 330, y: -340, scale: 1 });
    });

    it('keeps few enough points, with both ends', () => {
        const long = Array.from({ length: 900 }, (_, index): DraftPoint => [index / 1000, 0.5]);
        const kept = markPoints('circle', long);
        expect(kept).toHaveLength(160);
        expect([kept[0], kept[159]]).toEqual([long[0], long[899]]);
        expect(markPoints('arrow', long)).toEqual([long[0], long[899]]);
        expect(markPoints('dot', long)).toEqual([long[0]]);
    });

    it('draws lines in board pixels and puts the number where the mark starts', () => {
        expect(markPath(mark([[0, 0], [0.5, 0.5]]), boards[0], 1)).toBe('M0 0L500 250');
        expect(markPath(mark([[0.1, 0.1]], 'dot'), boards[0], 1)).toBe('');
        expect(markPath(mark([[0, 0], [0.5, 0]], 'arrow'), boards[0], 1)).toMatch(/^M0 0L500 0M/);
        expect(badgeAt(mark([[0.3, 0.4], [0.1, 0.8]]), boards[0])).toEqual({ x: 100, y: 200 });
    });

    it('reads back only well-formed marks', () => {
        const good = mark([[0.1, 0.2]], 'dot');
        expect(readMark(JSON.parse(JSON.stringify(good)))).toEqual(good);
        for (const bad of [undefined, null, 'x', {}, { ...good, kind: 'star' }, { ...good, points: [] }, { ...good, points: [[1]] }, { ...good, board: 'a' }]) expect(readMark(bad)).toBeUndefined();
    });
});
