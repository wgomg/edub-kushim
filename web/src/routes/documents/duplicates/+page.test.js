import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import DuplicatesPage from './+page.svelte';
import { goto } from '$app/navigation';
import { page } from '$app/state';

const apiMocks = vi.hoisted(() => ({
	list: vi.fn(),
	decide: vi.fn(),
	scan: vi.fn()
}));
const { confirm } = vi.hoisted(() => ({ confirm: vi.fn() }));

vi.mock('$app/state', () => ({
	page: { url: new URL('http://localhost/documents/duplicates') }
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('$app/paths', () => ({ resolve: (p) => p }));

vi.mock('#lib/api.js', () => ({
	api: { duplicates: { list: apiMocks.list, decide: apiMocks.decide, scan: apiMocks.scan } }
}));

vi.mock('#lib/stores/confirmStore.svelte.js', () => ({ confirmStore: { confirm } }));
vi.mock('#lib/stores/toastStore.svelte.js', () => ({
	toastStore: { success: vi.fn(), error: vi.fn() }
}));
vi.mock('#lib/stores/authStore.svelte.js', () => ({
	authResolved: () => true,
	authEnabled: () => true,
	isEditor: () => true
}));

function pair(overrides = {}) {
	return {
		id: 1,
		group_id: 1,
		group_docs: 3,
		group_pairs: 3,
		doc_a_id: 1,
		doc_a_uuid: 'uuid-a',
		doc_a_title: 'Annual Report 2024',
		doc_a_original_type: 'application/pdf',
		doc_a_file_size: 2200000,
		doc_a_page_count: 24,
		doc_a_created_at: '2026-01-03T00:00:00Z',
		doc_a_has_thumbnail: false,
		doc_b_id: 2,
		doc_b_uuid: 'uuid-b',
		doc_b_title: 'annual-report-2024 (1)',
		doc_b_original_type: 'application/pdf',
		doc_b_file_size: 2200000,
		doc_b_page_count: 24,
		doc_b_created_at: '2026-02-12T00:00:00Z',
		doc_b_has_thumbnail: false,
		jaccard: 1,
		containment: 1,
		title_jaccard: 1,
		author_jaccard: 1,
		same_md5: true,
		same_sha512: true,
		same_text_hash: true,
		...overrides
	};
}

const idleScan = { state: 'idle', batch_id: '', last_completed_at: '2026-12-18T03:00:00Z' };

function envelope(results, total = results.length, scan = idleScan, threshold = 0.5) {
	return { results, total, scan, threshold };
}

const pairsFixture = [
	pair(),
	pair({
		id: 2,
		doc_b_id: 3,
		doc_b_uuid: 'uuid-c',
		doc_b_title: 'Annual Report 2024 — final FINAL',
		jaccard: 0.94,
		containment: 0.98,
		title_jaccard: 0.67,
		same_md5: false,
		same_sha512: false,
		same_text_hash: false
	}),
	pair({
		id: 3,
		doc_a_id: 2,
		doc_a_uuid: 'uuid-b',
		jaccard: 0.997,
		containment: 0.998,
		title_jaccard: 0.6,
		same_md5: false,
		same_sha512: false,
		same_text_hash: false
	}),
	pair({
		id: 4,
		doc_a_id: 4,
		doc_a_uuid: 'uuid-d',
		doc_a_title: 'Invoice 8841',
		doc_b_id: 5,
		doc_b_uuid: 'uuid-e',
		doc_b_title: 'Invoice 8841 (scan)',
		jaccard: 0.52,
		containment: 0.58,
		title_jaccard: 0.2,
		author_jaccard: null,
		same_md5: false,
		same_sha512: false,
		same_text_hash: false,
		group_id: 2,
		group_docs: 2,
		group_pairs: 1
	})
];

describe('duplicates review page', () => {
	beforeEach(() => {
		vi.clearAllMocks();
		page.url = new URL('http://localhost/documents/duplicates');
		goto.mockImplementation((target) => {
			page.url = new URL(target, 'http://localhost');
		});
		apiMocks.decide.mockResolvedValue({ ok: true, status: 204 });
		apiMocks.scan.mockResolvedValue({ ok: true, status: 202, data: { batch_id: 'b-1' } });
		apiMocks.list.mockResolvedValue(envelope(pairsFixture));
	});

	it('renders pair cards grouped with verdicts, badges and related-copy headers', async () => {
		render(DuplicatesPage);

		expect(await screen.findByText('4 open pairs')).toBeTruthy();
		expect(screen.getAllByText('Related copies')).toHaveLength(1);
		expect(screen.getByText('3 documents · 3 pairs')).toBeTruthy();
		expect(screen.getByText('100%')).toBeTruthy();
		expect(screen.getByText('99%')).toBeTruthy();
		expect(screen.getByText('Identical file')).toBeTruthy();
		expect(screen.getByText('Identical text')).toBeTruthy();
		expect(screen.getByText('Author match: no author data')).toBeTruthy();
		expect(screen.getAllByText('Not a Duplicate')).toHaveLength(4);
		expect(screen.getAllByText('Keep This Copy')).toHaveLength(8);
		expect(screen.getAllByText('Annual Report 2024')).toHaveLength(3);
		expect(screen.getAllByText(/24\s+pp/).length).toBeGreaterThan(0);
		expect(screen.getByText(/Review threshold 50%/)).toBeTruthy();
	});

	it('confirms a keep action naming both documents before deciding', async () => {
		confirm.mockResolvedValueOnce(true);
		render(DuplicatesPage);

		const keepButtons = await screen.findAllByText('Keep This Copy');
		await fireEvent.click(keepButtons[0]);

		await waitFor(() => expect(apiMocks.decide).toHaveBeenCalledWith(1, 2, 'keep_a'));
		expect(confirm).toHaveBeenCalledTimes(1);
		expect(confirm.mock.calls[0][0].title).toContain('Annual Report 2024');
		expect(confirm.mock.calls[0][0].message).toContain('annual-report-2024 (1)');
		expect(confirm.mock.calls[0][0].danger).toBe(true);
		expect(apiMocks.list).toHaveBeenCalledTimes(2);

		confirm.mockResolvedValueOnce(false);
		await fireEvent.click(screen.getAllByText('Keep This Copy')[0]);
		await waitFor(() => expect(confirm).toHaveBeenCalledTimes(2));
		expect(apiMocks.decide).toHaveBeenCalledTimes(1);
	});

	it('dismisses a pair in one click without a confirmation', async () => {
		render(DuplicatesPage);

		const dismissButtons = await screen.findAllByText('Not a Duplicate');
		await fireEvent.click(dismissButtons[0]);

		await waitFor(() => expect(apiMocks.decide).toHaveBeenCalledWith(1, 2, 'not_duplicate'));
		expect(confirm).not.toHaveBeenCalled();
		expect(apiMocks.list).toHaveBeenCalledTimes(2);
	});

	it('shows the queued scan strip with a task link and disables Run Scan', async () => {
		apiMocks.list.mockResolvedValue(
			envelope(pairsFixture, 4, { state: 'queued', batch_id: 'b-7', last_completed_at: null })
		);
		render(DuplicatesPage);

		expect(await screen.findByText(/Duplicate scan queued/)).toBeTruthy();
		expect(screen.getByText('View Task ↗').getAttribute('href')).toBe('tasks?batch=b-7');
		expect(screen.getByText('Scan Queued').closest('button').disabled).toBe(true);
	});

	it('distinguishes a filtered empty state from an empty queue', async () => {
		apiMocks.list.mockResolvedValue(envelope([], 0));
		page.url = new URL('http://localhost/documents/duplicates?q=zzz');
		render(DuplicatesPage);

		expect(await screen.findByText('No pairs match these filters.')).toBeTruthy();
		const clearButtons = screen.getAllByText('Clear Filters');
		await fireEvent.click(clearButtons[clearButtons.length - 1]);

		const target = goto.mock.calls.at(-1)[0];
		expect(new URLSearchParams(target.split('?')[1] ?? '').get('q')).toBeNull();
	});

	it('shows the plain empty state when the queue is empty', async () => {
		apiMocks.list.mockResolvedValue(envelope([], 0));
		render(DuplicatesPage);

		expect(await screen.findByText('No open duplicate pairs')).toBeTruthy();
		expect(screen.queryByText('Clear Filters')).toBeNull();
	});
});
