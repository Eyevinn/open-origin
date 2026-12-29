// "0s" switches the RTMP door's idle clock off (dev-236), and the door reads a
// negative value the same way — so a minus sign would switch the clock off
// without the document saying so. Refused, with the spelling that does.
listeners: rtmp: {port: 1935, idleTimeout: "-5s"}
