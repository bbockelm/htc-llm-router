import { describe, expect, it } from 'vitest';
import { adminAuthorization, hostName } from './devAdminKey';

describe('adminAuthorization', () => {
  it('sends the key to the admin routes from a local host', () => {
    for (const host of ['localhost:3000', '127.0.0.1:3000', '[::1]:3000', 'LOCALHOST', '127.0.0.1']) {
      expect(adminAuthorization('/ui/api/stats', host, 'k')).toBe('Bearer k');
      expect(adminAuthorization('/admin/tokens', host, 'k')).toBe('Bearer k');
    }
  });

  it('never sends the key to the public page or its data', () => {
    for (const path of ['/public/api/status', '/public/api/models/m/events', '/public/api/models/m/wait', '/public/', '/ui/', '/ui/_next/x.js', '/']) {
      expect(adminAuthorization(path, 'localhost:3000', 'k')).toBeUndefined();
    }
  });

  it('sends nothing for another host', () => {
    for (const host of ['evil.example:3000', 'localhost.evil.example', '127.0.0.1.evil.example:3000', '[::2]:3000', '0.0.0.0:3000', '']) {
      expect(adminAuthorization('/admin/tokens', host, 'k')).toBeUndefined();
    }
    expect(adminAuthorization('/admin/tokens', null, 'k')).toBeUndefined();
  });

  it('sends nothing without a key', () => {
    expect(adminAuthorization('/admin/tokens', 'localhost:3000', undefined)).toBeUndefined();
    expect(adminAuthorization('/admin/tokens', 'localhost:3000', '')).toBeUndefined();
  });
});

describe('hostName', () => {
  it('drops the port', () => {
    expect(hostName('localhost:3000')).toBe('localhost');
    expect(hostName('[::1]:3000')).toBe('[::1]');
    expect(hostName('[::1]')).toBe('[::1]');
    expect(hostName('127.0.0.1')).toBe('127.0.0.1');
  });
});
