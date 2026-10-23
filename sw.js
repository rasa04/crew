// Crew's service worker: shows what the daemon pushes (who waits on the human,
// and where), and a tap opens that room in Crew's window, or a new one.
self.addEventListener('activate', e => e.waitUntil(clients.claim())); // the open page too, so a tap can take it to the room
self.addEventListener('push', e => {
  let m = {};
  try { m = e.data.json(); } catch {} // a push shows something, always: a phone stops those that show nothing
  e.waitUntil(self.registration.showNotification(m.title || 'Crew', {body: m.body || '', tag: m.tag, icon: '/icon.png', data: m.url || '/'}));
});
self.addEventListener('notificationclick', e => {
  e.notification.close();
  const url = new URL(e.notification.data || '/', self.location.origin).href;
  e.waitUntil((async () => {
    const [w] = await clients.matchAll({type: 'window', includeUncontrolled: true});
    if (!w) return clients.openWindow(url);
    await w.focus();
    if (w.url !== url) await w.navigate(url).catch(() => clients.openWindow(url));
  })());
});
