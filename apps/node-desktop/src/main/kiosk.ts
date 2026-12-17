// Set by the supervised single-screen launcher, never by interactive installs.
export const kiosk = process.platform === "linux" && process.env.CUELIGHT_LINUX_KIOSK === "1";
