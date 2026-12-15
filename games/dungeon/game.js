import { connect } from "./sdk/controlset.js";
import { draw } from "./art.js";

const $ = selector => document.querySelector(selector);
const cursor = $(".cursor");
const nav = $("nav");
const tones = ["Low", "High", "Hush"];
const pad = connect({ onControl(id, value) { if (id === "path") choose(value); }, onInput });
const heart = '<path d="M1 2h3v1h1V2h3v1h1v3H8v1H7v1H6v1H5v1H4V9H3V8H2V7H1V6H0V3h1z"/>';
let hp, pack, tone, echo, choices, selected, fade, room;

function start() {
  hp = 4;
  pack = new Set(["Tin coin"]);
  tone = Math.floor(Math.random() * 3);
  echo = [];
  enter("gate");
}

// Choices resolve against this room's inventory, never an index from an old screen.
function enter(id, news = "") {
  room = hp <= 0 ? "lost" : id;
  const has = item => pack.has(item);
  const path = (label, next, effect, note) => ({ label, next, effect, note });
  const spend = item => () => pack.delete(item);
  const add = item => () => pack.add(item);
  const hurt = amount => () => { hp = Math.max(0, hp - amount); };
  const scenes = {
    gate: [1, "The sunken gate", "The town lost its morning. Wake the bell at the bottom of the well.", "bell", [
      path("Follow the lanterns", "market"),
      path("Climb the briars  ·  −1 HP", "nest", hurt(1)),
      path("Ring the cracked bell", "echo", null, "The stone sings back."),
    ]],
    market: [2, "Moth market", "A moth in a velvet coat offers you one trade. It has no change.", "moth", [
      path("Buy a brass key", "river", () => { pack.delete("Tin coin"); pack.add("Brass key"); }),
      path("Buy a jar of light", "river", () => { pack.delete("Tin coin"); pack.add("Fireflies"); }),
      path("Keep the coin", "river"),
    ]],
    nest: [2, "The lost nest", "A silver egg hums in a nest of thorns. Something inside taps twice.", "egg", [
      path("Carry the egg", "river", add("Moon egg")),
      path("Pick the healing bloom", "river", () => { hp = 4; }, "The bloom heals you."),
      path("Slip through the roots", "echo", add("Brass key")),
    ]],
    river: [3, "Ink crossing", "The ferryman counts your pockets. Below his raft, teeth catch the light.", "ghost", [
      has("Tin coin") && path("Pay the ferryman", "echo", spend("Tin coin")),
      has("Fireflies") && path("Light the stepping stones", "echo"),
      path("Swim across  ·  −2 HP", "echo", hurt(2)),
      path("Take the long way", "garden", hurt(1)),
    ]],
    garden: [4, "The blind garden", "Two flowers offer a drink. The one that lies glows in the dark.", "flower", [
      path("Sip the dark bloom  ·  +1 HP", "echo", () => { hp = Math.min(4, hp + 1); }),
      path("Bottle the glowing sap", "echo", add("Sun sap")),
    ]],
    echo: [5, "The echo vault", `Three chimes open the vault. Remember: ${[0,1,2].map(i => tones[(tone+i)%3]).join("  ·  ")}.`, "bell", [
      path("Play the chimes", "chime"),
      has("Brass key") && path("Unlock the side door", "warden", spend("Brass key")),
      path("Squeeze through  ·  −2 HP", "warden", hurt(2)),
    ]],
    chime: [5, "Three chimes", echo.length ? `${echo.join("  ·  ")}  ·  …` : "What did the stones sing?", "bells",
      tones.map((label, n) => path(label, () => {
        if (n !== (tone + echo.length) % 3) {
          echo = []; hp--; return ["echo", "Wrong note. −1 HP."];
        }
        echo.push(label);
        if (echo.length < 3) return ["chime"];
        pack.add("Star note"); return ["warden", "A star note falls into your palm."];
      }))],
    warden: [6, "Keeper of sleep", "The keeper wants a night-light. Behind it hangs the missing morning.", "ghost", [
      has("Fireflies") && path("Release the fireflies", "heart", spend("Fireflies")),
      has("Sun sap") && path("Offer the sun sap", "heart", spend("Sun sap")),
      has("Moon egg") && path("Hatch the moon egg", "moon", spend("Moon egg")),
      has("Star note") && path("Sing a lullaby  ·  −1 HP", "heart", hurt(1)),
      path("Run for the bell  ·  −2 HP", "heart", hurt(2)),
    ].filter(Boolean).slice(0, 3)],
    heart: [7, "Heart of the well", "The bell is cold. Its clapper is missing. What will you give it?", "bell", [
      has("Star note") && path("Sound the star note", "dawn", spend("Star note")),
      has("Tin coin") && path("Drop in the tin coin", "gold", spend("Tin coin")),
      path("Give a heartbeat  ·  −1 HP", "dawn", hurt(1)),
    ]],
    moon: [7, "A second moon", "The hatchling lights the well. Up above, the town wakes to two moons.", "moth", []],
    gold: [7, "A rain of coins", "The bell rings like a till. The town wakes up rich. The moth retires.", "bell", []],
    dawn: [7, "Morning returns", "The bell gives a single bright note. Six hundred sleepy windows open.", "bell", []],
    lost: [0, "Lost in the well", "Your footsteps fade. In the village above, the clocks stay still.", "ghost", []],
  };
  const [floor, title, text, art, paths] = scenes[room];
  choices = paths.filter(Boolean);
  const ending = !choices.length;
  if (ending) choices.push(path("Descend again", "gate"));
  const bag = [...pack].join("  ·  ") || "Empty pack";
  $(".life").innerHTML = Array.from({length: 4}, (_, n) => `<svg viewBox="0 0 9 11" class="${n >= hp ? "lost" : ""}">${heart}</svg>`).join("");
  $(".life").setAttribute("aria-label", `${hp} of 4 HP`);
  $(".bag").textContent = bag;
  $(".floor").textContent = ending ? (hp ? "Ending  ·  " + ({moon:"01",gold:"02",dawn:"03"})[room] + " / 03" : "Game over") : `Depth 0${floor} / 07`;
  $("h1").textContent = title;
  $("p").textContent = (hp && news ? `${news} ` : "") + text;
  nav.replaceChildren(...choices.map(({label}, index) => {
    const button = document.createElement("button");
    const key = document.createElement("b");
    key.textContent = `0${index + 1}`;
    button.append(key, label);
    button.onpointerenter = () => highlight(index);
    button.onclick = () => choose(String(index + 1));
    return button;
  }));
  highlight(0);
  draw(art, room, floor, ending && hp > 0);
  pad.set({version:1, title:"The Bell Below", status:`HP ${hp} / 4\n${bag}`, widgets:[{
    type:"choice", id:"path", label:title, options:choices.map(({label}, i) => ({id:String(i+1),label})),
  }]});
}

function choose(value) {
  const choice = choices[Number(value) - 1];
  if (!choice) return;
  if (choice.next === "gate") { start(); return; }
  choice.effect?.();
  if (typeof choice.next === "function") enter(...choice.next());
  else enter(choice.next, choice.note);
}
function highlight(index) {
  selected = (index + choices.length) % choices.length;
  Array.from(nav.children).forEach((button,i) => button.classList.toggle("active", i === selected));
}
function onInput(event) {
  if (event.type === "pointer") {
    const x = event.x * (innerWidth-1), y = event.y * (innerHeight-1);
    const bounds = $("main").getBoundingClientRect();
    cursor.hidden = false;
    cursor.style.left = `${x-bounds.left}px`;
    cursor.style.top = `${y-bounds.top}px`;
    clearTimeout(fade);
    fade = setTimeout(() => { cursor.hidden = true; }, 2200);
    const button = document.elementFromPoint(x,y)?.closest("button");
    if (button) {
      highlight(Array.from(nav.children).indexOf(button));
      if (event.state === "click" || event.state === "up") button.click();
    }
  } else if (event.type === "wheel") highlight(selected + Math.sign(event.deltaY));
  else if (event.type === "text") choose(event.text);
  else if (["ArrowLeft","ArrowUp"].includes(event.key)) highlight(selected - 1);
  else if (["ArrowRight","ArrowDown"].includes(event.key)) highlight(selected + 1);
  else if (event.key === "Enter" || event.key === "Space") choose(String(selected + 1));
  else if (/^[1-3]$/.test(event.key)) choose(event.key);
}
addEventListener("keydown", event => {
  if (event.key === "Tab" || event.altKey || event.metaKey || event.ctrlKey) return;
  event.preventDefault();
  if (!event.repeat) onInput({ type:"key", key:event.key });
});
nav.addEventListener("focusin", e => highlight(Array.from(nav.children).indexOf(e.target)));
start();
