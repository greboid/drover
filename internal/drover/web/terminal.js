"use strict";

const terminalForm = document.getElementById("terminal-form");
const terminalScreen = document.getElementById("terminal-screen");
const terminalStatus = document.getElementById("terminal-status");
const connectButton = document.getElementById("terminal-connect");
const disconnectButton = document.getElementById("terminal-disconnect");
const terminal = new Terminal({
  cursorBlink: true, scrollback: 5000, fontSize: 13,
  fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
  theme: { background: '#16181c', foreground: '#d4d6da', cursor: '#d4d6da' },
  disableStdin: true,
});
const fit = new FitAddon.FitAddon();
terminal.loadAddon(fit);
terminal.open(terminalScreen);
fit.fit();
let socket;
let completed = false;

function showStatus(text, connected) {
  terminalStatus.textContent = text;
  connectButton.disabled = connected;
  disconnectButton.disabled = !connected;
  terminal.options.disableStdin = !connected || socket?.readyState !== WebSocket.OPEN;
}

function sendBytes(bytes) {
  if (socket?.readyState !== WebSocket.OPEN) return;
  for (let offset = 0; offset < bytes.length; offset += 16384) {
    socket.send(bytes.subarray(offset, offset + 16384));
  }
}

terminal.onData(data => sendBytes(new TextEncoder().encode(data)));
terminal.onBinary(data => sendBytes(Uint8Array.from(data, c => c.charCodeAt(0))));
terminal.onResize(({ rows, cols }) => {
  if (socket?.readyState === WebSocket.OPEN) socket.send(JSON.stringify({ Rows: rows, Cols: cols }));
});
new ResizeObserver(() => fit.fit()).observe(terminalScreen);

terminalForm.addEventListener("submit", event => {
  event.preventDefault();
  if (socket) return;
  fit.fit();
  terminal.reset();
  completed = false;
  const url = new URL(terminalForm.action);
  url.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  url.search = new URLSearchParams(new FormData(terminalForm));
  url.searchParams.set('rows', terminal.rows);
  url.searchParams.set('cols', terminal.cols);
  socket = new WebSocket(url);
  socket.binaryType = 'arraybuffer';
  showStatus('Connecting…', true);
  socket.addEventListener('open', () => {
    showStatus('Connected', true);
    terminal.focus();
    socket.send(JSON.stringify({ Rows: terminal.rows, Cols: terminal.cols }));
  });
  socket.addEventListener('message', event => {
    if (event.data instanceof ArrayBuffer) {
      terminal.write(new Uint8Array(event.data));
      return;
    }
    const result = JSON.parse(event.data);
    if (result.Done) {
      completed = true;
      terminal.options.disableStdin = true;
      terminalStatus.textContent = result.Error || 'Session ended';
    }
  });
  socket.addEventListener('error', () => {
    if (!completed) terminalStatus.textContent = 'Could not connect to the terminal';
  });
  socket.addEventListener('close', event => {
    const status = completed ? terminalStatus.textContent : event.wasClean ? 'Disconnected' : 'Terminal connection closed';
    socket = undefined;
    showStatus(status, false);
  });
});

disconnectButton.addEventListener('click', () => socket?.close());
window.addEventListener('pagehide', () => socket?.close());
