import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import CoverageReview from './CoverageReview.svelte';

const { auditFlags, createAuditValue } = vi.hoisted(() => ({
	auditFlags: vi.fn(),
	createAuditValue: vi.fn()
}));

vi.mock('$app/state', () => ({
	page: { url: { searchParams: new URLSearchParams(), pathname: '/tags', hash: '' } }
}));
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('$app/paths', () => ({
	resolve: (path) => (String(path).startsWith('/') ? path : `/${path}`)
}));
vi.mock('#lib/api.js', () => ({
	api: {
		tags: {
			auditFlags,
			reevaluateAudit: vi.fn(),
			applyAuditFlag: vi.fn(),
			dismissAuditFlag: vi.fn(),
			createAuditValue
		}
	}
}));
vi.mock('#lib/stores/confirmStore.svelte.js', () => ({ confirmStore: { confirm: vi.fn() } }));
vi.mock('#lib/stores/toastStore.svelte.js', () => ({
	toastStore: { success: vi.fn(), error: vi.fn() }
}));
vi.mock('#lib/stores/authStore.svelte.js', () => ({
	authEnabled: () => true,
	isEditor: () => true
}));

function card(overrides = {}) {
	return {
		document_id: 42,
		document_uuid: 'doc-uuid-1234',
		document_title: 'Coverage doc',
		flagged_at: '2026-09-01T00:00:00Z',
		current_tags: ['repair', 'tools'],
		flags: [
			{
				id: 1,
				tag_name: 'missing topic',
				class: 'missing',
				source: 'trigger',
				created_at: '2026-09-01T00:00:00Z'
			}
		],
		...overrides
	};
}

describe('CoverageReview', () => {
	beforeEach(() => {
		auditFlags.mockReset();
		createAuditValue.mockReset();
	});

	it('links the flagged document title to its detail page by public uuid', async () => {
		auditFlags.mockResolvedValue({ results: [card()], total: 1, total_flags: 1 });

		render(CoverageReview);

		const link = await screen.findByRole('link', { name: 'Coverage doc' });
		expect(link.getAttribute('href')).toBe('/documents/doc-uuid-1234');
		expect(screen.queryByText('missing topic')).toBeNull();
		await fireEvent.click(screen.getByRole('button', { name: 'Toggle details for Coverage doc' }));
		expect(await screen.findByText('missing topic')).toBeTruthy();
		expect(screen.getByText('repair')).toBeTruthy();
		expect(screen.getByText('tools')).toBeTruthy();
	});

	it('pages forward and back with the pager buttons', async () => {
		auditFlags.mockImplementation((_limit, offset) =>
			Promise.resolve({
				results: [
					card({
						document_id: offset === 0 ? 101 : 102,
						document_title: offset === 0 ? 'first flagged doc' : 'second flagged doc'
					})
				],
				total: 51,
				total_flags: 51
			})
		);

		render(CoverageReview);
		expect(await screen.findByRole('link', { name: 'first flagged doc' })).toBeTruthy();
		expect(screen.getByRole('button', { name: 'Prev' }).disabled).toBe(true);
		expect(screen.getByRole('combobox', { name: /per page/i }).value).toBe('25');

		await fireEvent.click(screen.getByRole('button', { name: 'Next' }));

		expect(await screen.findByRole('link', { name: 'second flagged doc' })).toBeTruthy();
		expect(auditFlags).toHaveBeenLastCalledWith(
			25,
			25,
			expect.objectContaining({ q: '', class: '', source: '' })
		);
		expect(
			screen.getByRole('button', { name: 'Prev' }).disabled,
			'Prev must enable on page 2'
		).toBe(false);
		expect(screen.getByText(/page 2 of 3/)).toBeTruthy();

		await fireEvent.click(screen.getByRole('button', { name: 'Prev' }));

		expect(await screen.findByRole('link', { name: 'first flagged doc' })).toBeTruthy();
		expect(auditFlags).toHaveBeenLastCalledWith(
			25,
			0,
			expect.objectContaining({ q: '', class: '', source: '' })
		);
		expect(screen.getByRole('button', { name: 'Prev' }).disabled).toBe(true);
	});

	it('forwards the filter input to the audit API', async () => {
		auditFlags.mockResolvedValue({ results: [card()], total: 1, total_flags: 1 });

		render(CoverageReview);
		const input = await screen.findByPlaceholderText('Filter by tag name…');
		await fireEvent.input(input, { target: { value: 'missing' } });
		await fireEvent.blur(input);

		await waitFor(() =>
			expect(auditFlags).toHaveBeenLastCalledWith(25, 0, expect.objectContaining({ q: 'missing' }))
		);
	});

	it('marks a gray proposal already assigned when the document carries the tag', async () => {
		auditFlags.mockResolvedValue({
			results: [
				card({
					flags: [
						{
							id: 2,
							tag_name: 'repair',
							class: 'gray',
							source: 'trigger',
							created_at: '2026-09-01T00:00:00Z'
						}
					]
				})
			],
			total: 1,
			total_flags: 1
		});

		render(CoverageReview);
		await fireEvent.click(
			await screen.findByRole('button', { name: 'Toggle details for Coverage doc' })
		);

		expect(await screen.findByText('already assigned')).toBeTruthy();
		expect(screen.getByRole('button', { name: 'Apply' })).toBeTruthy();
	});

	it('counts bulk buttons over gray flags only', async () => {
		auditFlags.mockResolvedValue({
			results: [
				card({
					flags: [
						{
							id: 3,
							tag_name: 'gray one',
							class: 'gray',
							source: 'trigger',
							created_at: '2026-09-01T00:00:00Z'
						},
						{
							id: 4,
							tag_name: 'gray two',
							class: 'gray',
							source: 'lexical',
							created_at: '2026-09-01T00:00:00Z'
						},
						{
							id: 5,
							tag_name: 'missing topic',
							class: 'missing',
							source: 'trigger',
							created_at: '2026-09-01T00:00:00Z'
						}
					]
				}),
				card({
					document_id: 43,
					document_uuid: 'doc-uuid-5678',
					document_title: 'Missing only doc',
					flags: [
						{
							id: 6,
							tag_name: 'other missing',
							class: 'missing',
							source: 'trigger',
							created_at: '2026-09-01T00:00:00Z'
						}
					]
				})
			],
			total: 2,
			total_flags: 4
		});

		render(CoverageReview);
		await fireEvent.click(
			await screen.findByRole('button', { name: 'Toggle details for Coverage doc' })
		);

		expect(screen.getAllByText('Apply all gray (2)')).toHaveLength(1);
		expect(screen.getByText('Dismiss all gray (2)')).toBeTruthy();
		expect(screen.queryByText('Apply all gray (1)')).toBeNull();
		expect(screen.getAllByRole('button', { name: 'Create value' })).toHaveLength(1);
	});

	it('keeps a registered missing value out of the action buttons', async () => {
		createAuditValue.mockResolvedValue({ ok: true, status: 204 });
		auditFlags.mockResolvedValue({ results: [card()], total: 1, total_flags: 1 });

		render(CoverageReview);
		await fireEvent.click(
			await screen.findByRole('button', { name: 'Toggle details for Coverage doc' })
		);
		await fireEvent.click(screen.getByRole('button', { name: 'Create value' }));

		expect(
			await screen.findByText('✓ Value registered — awaiting the next audit pass')
		).toBeTruthy();
		expect(screen.queryByRole('button', { name: 'Create value' })).toBeNull();
	});

	it('shows the queue-clear and filtered no-match states', async () => {
		auditFlags.mockResolvedValue({ results: [], total: 0, total_flags: 0 });

		render(CoverageReview);
		expect(await screen.findByText(/Queue is clear/)).toBeTruthy();

		await fireEvent.click(screen.getByRole('button', { name: 'Missing' }));
		expect(await screen.findByText(/No flags match the current filters/)).toBeTruthy();

		await fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }));
		expect(await screen.findByText(/Queue is clear/)).toBeTruthy();
	});
});
