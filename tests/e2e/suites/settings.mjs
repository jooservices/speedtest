import { settingsFixture } from '../steps/settings.mjs';
import { generalSettings } from './settings/general.mjs';
import { locationSettings } from './settings/location.mjs';
import { notificationsSettings } from './settings/notifications.mjs';
import { dataSettings } from './settings/data.mjs';
import { historySettings } from './settings/history.mjs';
import { accessSettings } from './settings/access.mjs';

export function settingsSuite(T, ctx) {
  const fixture = settingsFixture(T, ctx);
  return {
    ...generalSettings(fixture),
    ...locationSettings(fixture),
    ...notificationsSettings(fixture),
    ...dataSettings(fixture),
    ...historySettings(fixture),
    ...accessSettings(fixture),
  };
}
