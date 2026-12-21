import { describe, it, expect, afterEach } from 'vitest';
import { cleanup, render, screen } from '@testing-library/svelte';
import BatchOverviewPanel from './BatchOverviewPanel.svelte';

const batch = {
	batch_id: 'abcd1234-0000-0000-0000-000000000000',
	origin: 'api',
	created_at: new Date().toISOString(),
	status: 'processing',
	total: 4,
	waiting: 1,
	pending: 1,
	processing: 1,
	completed: 1,
	failed: 0,
	cancelled: 0,
	discarded: 0,
	duration_ms: null,
	owner_state: ''
};

describe('BatchOverviewPanel', () => {
	afterEach(cleanup);

	it('includes waiting tasks in the task breakdown bar', () => {
		render(BatchOverviewPanel, { recentBatches: [batch], now: Date.now() });

		expect(screen.getByText('Waiting')).toBeTruthy();
		const waiting = screen.getByTitle('1 waiting');
		const bar = waiting.parentElement;
		const widths = [...bar.children].map((seg) =>
			parseFloat(seg.getAttribute('style').match(/width:\s*([\d.]+)%/)[1])
		);
		expect(widths).toHaveLength(4);
		const sum = widths.reduce((a, b) => a + b, 0);
		expect(sum).toBeGreaterThan(99.9);
		expect(sum).toBeLessThan(100.1);
	});
});
