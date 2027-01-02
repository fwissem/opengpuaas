// The switch Managed by OpenGPUaaS of a GPU node (docs/test-workflows.md
// A29-A31), CI only: on a cluster it would take a real node out of its pools.
import { toast } from '../lib/portal.mjs';

const nodeRow = (w, node) => w.page.locator(`li[id="node-${node}"]`);
const nodeSwitch = (w, node) => nodeRow(w, node).getByRole('switch', { name: `Managed by OpenGPUaaS: node ${node}`, exact: true });

// isOn asserts where the switch of node stands.
async function isOn(w, node, on) {
  w.must((await nodeSwitch(w, node).count()) === 1, `node ${node} has no switch of its own name`);
  const checked = await nodeSwitch(w, node).getAttribute('aria-checked');
  w.must(checked === String(on), `the switch of node ${node} says aria-checked="${checked}", not ${on}`);
}

const takeOut = (w, node, says) => w.destructive(`Take node ${node} out`, () => nodeSwitch(w, node).click(), {
  heading: `Take node ${node} out of OpenGPUaaS?`,
  says,
  button: 'Take out of OpenGPUaaS',
});
const bringBack = (w, node) => w.destructive(`Bring node ${node} back`, () => nodeSwitch(w, node).click(), {
  heading: `Bring node ${node} back to OpenGPUaaS?`,
  says: /The node rejoins its pools\.[\s\S]*It can be undone/,
  button: 'Bring back to OpenGPUaaS',
});

export const journeys = [
  {
    id: 'A-nodes',
    persona: 'admin',
    needs: ['namespace', 'reservation', 'nodeHeld', 'nodeFree', 'nodeBusy', 'pod'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/pools', { label: 'open Pools and cards' });

      // A29: a node without a reservation, out and back.
      await isOn(w, fx.nodeFree, true);
      await w.see(nodeRow(w, fx.nodeFree), 'no reservation', 'the line of the free node');
      const free = /No reservation runs on it now\.[\s\S]*It can be undone/;
      await (await takeOut(w, fx.nodeFree, free)).cancel();
      await isOn(w, fx.nodeFree, true);
      await (await takeOut(w, fx.nodeFree, free)).confirm();
      await toast(w, 'Node taken out of OpenGPUaaS.');
      await isOn(w, fx.nodeFree, false);
      await w.see(nodeRow(w, fx.nodeFree), 'Not managed', 'the state of the node taken out');
      await (await bringBack(w, fx.nodeFree)).cancel();
      await isOn(w, fx.nodeFree, false);
      await (await bringBack(w, fx.nodeFree)).confirm();
      await toast(w, 'Node brought back to OpenGPUaaS.');
      await isOn(w, fx.nodeFree, true);
      w.check(!/Not managed|Coming back/.test(await nodeRow(w, fx.nodeFree).innerText()), 'the node brought back still reads as outside');

      // A30: a node with a reservation leaves, and the reservation stays.
      await isOn(w, fx.nodeHeld, true);
      const held = await takeOut(w, fx.nodeHeld, /1 reservation left .*the last ends /);
      const holder = page.locator('#node-holders li', { hasText: `${fx.namespace}/${fx.reservation}` });
      w.must((await holder.count()) === 1, 'the confirmation does not list the reservation on the node');
      const remove = await holder.getByRole('link', { name: 'Delete now', exact: true }).getAttribute('href');
      w.check(remove.startsWith(`/admin/assignments/${fx.namespace}/${fx.reservation}/delete?uid=`), `Delete now leads to ${remove}`);
      await held.confirm();
      await toast(w, 'Node taken out of OpenGPUaaS.');
      await isOn(w, fx.nodeHeld, false);
      await w.see(nodeRow(w, fx.nodeHeld), /Leaving OpenGPUaaS - 1 reservation left, last ends /, 'the state of the node that leaves');
      await w.scan('Pools and cards with nodes outside', true);

      // A31: no way back while a pod uses the GPUs of the node.
      await isOn(w, fx.nodeBusy, false);
      await w.click(nodeSwitch(w, fx.nodeBusy), 'open the switch of the node a pod uses');
      const refused = page.locator('#node-refused');
      await w.see(refused, /Not possible yet: 1 pod/, 'the refusal');
      await w.see(refused, fx.pod, 'the pod that uses the GPUs');
      w.check((await page.getByRole('button', { name: 'Bring back to OpenGPUaaS' }).count()) === 0, 'the refused page still offers the button');
      await w.click(page.getByRole('link', { name: 'Back to the nodes', exact: true }), 'Back to the nodes');
      await isOn(w, fx.nodeBusy, false);
    },
  },
];
