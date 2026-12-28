import { MAX_VOICE_DURATION_MS } from './protocol';

export interface VoiceUploadMeta {
  durationMs: number;
  mimeType: string;
  waveform: number[];
}

export interface UploadVoiceOptions {
  storageBase: string;
  appName: string;
  getToken: () => Promise<string>;
}

export interface UploadedVoiceAttachment {
  storage_file_id: string;
  attachment_type: 'file';
  metadata: Record<string, unknown>;
}

export async function uploadVoiceAttachment(
  file: File,
  meta: VoiceUploadMeta,
  options: UploadVoiceOptions,
): Promise<UploadedVoiceAttachment> {
  const token = await options.getToken();
  if (!token) throw new Error('Authentication required');

  const form = new FormData();
  form.append('file', file, file.name);

  const base = options.storageBase.replace(/\/+$/, '');
  const endpoint = `${base}/api/v1/files`;

  let res: Response;
  try {
    res = await fetch(endpoint, {
      method: 'POST',
      headers: {
        Authorization: `Bearer ${token}`,
        'X-App-Name': options.appName,
      },
      body: form,
    });
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    throw new Error(`Voice upload network/CORS error (${endpoint}): ${msg}`);
  }

  if (!res.ok) {
    const text = await res.text().catch(() => '');
    throw new Error(`Voice upload failed (HTTP ${res.status}): ${text || res.statusText}`);
  }

  const data = (await res.json()) as Record<string, unknown>;
  return {
    storage_file_id: String(data.id),
    attachment_type: 'file',
    metadata: {
      original_name: file.name,
      mime_type: meta.mimeType,
      file_size: file.size,
      kind: 'voice',
      duration_ms: Math.min(MAX_VOICE_DURATION_MS, Math.max(0, Math.round(meta.durationMs))),
      waveform: meta.waveform,
    },
  };
}
