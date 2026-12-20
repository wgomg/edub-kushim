const DOCX_MIME = 'application/vnd.openxmlformats-officedocument.wordprocessingml.document';
const ODT_MIME = 'application/vnd.oasis.opendocument.text';

/** Returns the short uppercase label for a document's original MIME type; unknown types read FILE. */
export function typeLabel(mimeType) {
	if (!mimeType) return 'FILE';
	if (mimeType === 'application/pdf') return 'PDF';
	if (mimeType.startsWith('image/')) return 'IMAGE';
	if (mimeType === DOCX_MIME) return 'DOCX';
	if (mimeType === ODT_MIME) return 'ODT';
	return 'FILE';
}

/**
 * Returns the icon name and its Tailwind color class for a document's original MIME type, so every document
 * surface renders the same icon vocabulary.
 */
export function docIcon(mimeType) {
	if (mimeType === 'application/pdf') {
		return { name: 'file-pdf', colorClass: 'text-terracotta-500' };
	}
	if (mimeType?.startsWith('image/')) {
		return { name: 'file-image', colorClass: 'text-emerald-400' };
	}
	if (mimeType === DOCX_MIME || mimeType === ODT_MIME) {
		return { name: 'file-text', colorClass: 'text-lapis-400' };
	}
	return { name: 'file', colorClass: 'text-parchment-500' };
}
