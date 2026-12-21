import { describe, it, expect, afterEach } from 'vitest';
import { cleanup, render, screen } from '@testing-library/svelte';
import TaskStatusPanel from './TaskStatusPanel.svelte';

const base = {
	waiting: 0,
	pending: 0,
	processing: 0,
	completed: 0,
	failed: 0,
	cancelled: 0,
	discarded: 0
};

describe('TaskStatusPanel', () => {
	afterEach(cleanup);

	it('renders em dashes when the 7-day window is empty', () => {
		render(TaskStatusPanel, {
			...base,
			health: { completed_last_7d: 0, failed_last_7d: 0, avg_duration_ms: 0 }
		});
		expect(screen.getAllByText('—').length).toBe(2);
		expect(screen.getByText('No tasks in the last 7 days')).toBeTruthy();
		expect(screen.getByText('No completed tasks')).toBeTruthy();
	});

	it('renders 7-day rate, counts and duration when tasks completed', () => {
		render(TaskStatusPanel, {
			...base,
			health: { completed_last_7d: 42, failed_last_7d: 1, avg_duration_ms: 134000 }
		});
		expect(screen.getByText(/97[.,]7%/)).toBeTruthy();
		expect(screen.getByText('42 completed · 1 failed')).toBeTruthy();
		expect(screen.getByText('2 m 14 s')).toBeTruthy();
	});
});
