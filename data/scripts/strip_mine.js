// description: Dig a 1x2 horizontal strip mine tunnel forward N blocks with auto-tool selection and item collection. Args: {direction: "north|south|east|west", length: 8}
var dir = (args && args.direction) || "north";
var length = (args && args.length) || 8;
var vecs = {north: [0, -1], south: [0, 1], east: [1, 0], west: [-1, 0]};
var d = vecs[dir];
if (!d) throw new Error("invalid direction: " + dir);

var st = bot.status();
var x = Math.floor(st.pos[0]);
var y = Math.floor(st.pos[1]);
var z = Math.floor(st.pos[2]);
var dug = 0;

for (var i = 1; i <= length; i++) {
  var nx = x + d[0] * i;
  var nz = z + d[1] * i;
  // Abort if lava is adjacent to the next tunnel cell.
  var aheadFeet = bot.block({x: nx, y: y, z: nz});
  var aheadHead = bot.block({x: nx, y: y + 1, z: nz});
  if ((aheadFeet && aheadFeet.name && aheadFeet.name.indexOf("lava") >= 0) ||
      (aheadHead && aheadHead.name && aheadHead.name.indexOf("lava") >= 0)) {
    log("lava detected ahead at " + nx + "," + y + "," + nz + "; stopping strip mine");
    break;
  }
  if (aheadHead && aheadHead.solid) {
    bot.break({x: nx, y: y + 1, z: nz});
    dug++;
  }
  if (aheadFeet && aheadFeet.solid) {
    bot.break({x: nx, y: y, z: nz});
    dug++;
  }
  bot.goto({x: nx, y: y, z: nz, range: 0.8});
  if (i % 4 === 0) {
    bot.try("collect", {radius: 5});
  }
}

bot.try("collect", {radius: 6});
return {direction: dir, steps: length, blocks_dug: dug};
