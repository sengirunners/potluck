"""The shapes, colours and tapas of Mezze's picture, shared by the scripts that build its 3D files: build/mezze-robot.py
(the live robot) and build/mezze-props.py (the props of the lower page). Blender only; import it after the scene is
reset, since importing it makes the materials:

    sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); from mezze_shapes import *

A material keeps plain values (colour, roughness, glow) in its "mz" property: the files these scripts write carry those
values, and robot.js's shader lights them, so nothing here depends on Blender's own renderer.
"""
import bpy, bmesh, math, json
from mathutils import Vector


_mats = {}
def mat(name, color, rough=0.5, emit=0.0, spec=0.4, metal=0.0):
    if name in _mats: return _mats[name]
    m = bpy.data.materials.new(name)
    m["mz"] = json.dumps({"c": color, "r": rough, "e": emit})
    _mats[name] = m; return m

def put(o, m, flat=False, parent=None, loc=None):
    o.data.materials.clear(); o.data.materials.append(m)
    for p in o.data.polygons: p.use_smooth = not flat
    if parent: o.parent = parent
    if loc is not None: o.location = loc
    return o

def sphere(loc, r, m, sub=2, scale=(1,1,1), flat=False, parent=None, rot=(0,0,0)):
    # Smooth and at least two subdivisions: the family's forms are smooth gradients, not facets.
    bpy.ops.mesh.primitive_ico_sphere_add(subdivisions=max(2, sub), radius=r, location=loc)
    o = bpy.context.object; o.scale = scale; o.rotation_euler = rot
    return put(o, m, flat, parent)

def uvsphere(loc, r, m, scale=(1,1,1), parent=None, seg=24):
    seg = max(8, min(seg, 16))  # real time: fewer segments than the picture
    bpy.ops.mesh.primitive_uv_sphere_add(segments=seg, ring_count=seg // 2, radius=r, location=loc)
    o = bpy.context.object; o.scale = scale
    return put(o, m, False, parent)

def cyl(loc, r, h, m, verts=10, flat=True, rot=(0,0,0), parent=None):
    bpy.ops.mesh.primitive_cylinder_add(vertices=min(verts, 16), radius=r, depth=h, location=loc, rotation=rot)
    return put(bpy.context.object, m, flat, parent)

def box(loc, size, m, rot=(0,0,0), bevel=0.0, parent=None):
    bpy.ops.mesh.primitive_cube_add(location=loc, rotation=rot); o = bpy.context.object
    o.scale = size
    if bevel:
        bpy.context.view_layer.update()
        mod = o.modifiers.new("b", "BEVEL"); mod.width = bevel; mod.segments = 1
    return put(o, m, False, parent)

def limb(a, b, r, m, verts=8):
    a, b = Vector(a), Vector(b); d = b - a
    bpy.ops.mesh.primitive_cylinder_add(vertices=verts, radius=r, depth=d.length, location=(a + b) / 2)
    o = bpy.context.object
    o.rotation_euler = d.to_track_quat("Z", "Y").to_euler()
    return put(o, m, True)

# The family palette (the Mezze olive and the Potluck tiffin): picnic red, olive green, cream and a warm near-black
# ink, with a few warm neighbours (pimento, mustard, plum, deep olive) so the six plates stay apart. The old jewel
# names are kept so the scripts read as before: EMER is the olive, SAPH the ink, TEAL the deep olive.
CREAM = "#FFF6E3"
EMER, SAPH, RUBY, AMET, SAFF, TEAL, CORAL = "#8FA338", "#3A2A22", "#D23A26", "#6E2E3F", "#E3A630", "#4D6328", "#E8552B"
INK = "#2B1F1A"
# Every material is matte: the roughness is high and the shader (robot.js) has no gloss. A roughness under 0.3 marks a
# form that gets the logos' one crisp lighter highlight shape (the olive's crescent); everything else is a gradient.
cream = mat("cream", CREAM, .7)
sage = mat("emer", EMER, .6)
sky = mat("saph", SAPH, .7)
terra = mat("coral", CORAL, .6)
teal = mat("teal", TEAL, .6)
ink = mat("ink", INK, .7)
eye = mat("eye", "#FFE7A6", .3, emit=6)
red = mat("red", RUBY, .6)
stick_m = mat("stick", "#B8743A", .7)

# ---------- the plates and the tapas they carry ----------
def plate_mesh(rim_col):
    # The rim and the well meet at a step (0.3 to 0.4 radius), so the well reads as its own cream form.
    prof = [(0.0, 0.05), (0.3, 0.05), (0.36, 0.06), (0.4, 0.1), (0.52, 0.16), (0.56, 0.18), (0.6, 0.15), (0.58, 0.06), (0.48, 0.0), (0.25, 0.0), (0.0, 0.0)]
    bm = bmesh.new()
    vs = [bm.verts.new((r, 0, z)) for r, z in prof]
    es = [bm.edges.new((vs[i], vs[i + 1])) for i in range(len(vs) - 1)]
    bmesh.ops.spin(bm, geom=vs + es, cent=(0, 0, 0), axis=(0, 0, 1), angle=math.tau, steps=36)
    bmesh.ops.remove_doubles(bm, verts=bm.verts, dist=1e-4)
    bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
    me = bpy.data.meshes.new("plate"); bm.to_mesh(me); bm.free()
    o = bpy.data.objects.new("plate", me); bpy.context.collection.objects.link(o)
    me.materials.append(mat("pl" + rim_col, rim_col, .6)); me.materials.append(mat("well", "#F7EBD2", .75))
    for p in me.polygons:
        c = p.center; r = math.hypot(c.x, c.y)
        p.material_index = 1 if (c.z > 0.03 and r < 0.38) else 0
        p.use_smooth = True
    return o

def limb_local(P, a, b, r, m, verts=6):
    a, b = Vector(a), Vector(b); d = b - a
    bpy.ops.mesh.primitive_cylinder_add(vertices=verts, radius=r, depth=d.length, location=(a + b) / 2)
    o = bpy.context.object; o.rotation_euler = d.to_track_quat("Z", "Y").to_euler()
    put(o, m, True, P)

def disc(P, loc, r, h, m, axis=(0, 0, 1), verts=16):
    """A short smooth-sided cylinder facing along axis: a pimento, a slice of lemon, a pool of sauce."""
    bpy.ops.mesh.primitive_cylinder_add(vertices=verts, radius=r, depth=h, location=loc)
    o = bpy.context.object; o.rotation_euler = Vector(axis).to_track_quat("Z", "Y").to_euler()
    put(o, m, False, P)
    for p in o.data.polygons: p.use_smooth = abs(p.normal.z) < 0.5
    return o

olive_g = mat("olg", "#8FA338", .2)          # the Mezze olive's green, with its crescent highlight
olive_d = mat("old", "#3E4F22", .7)          # the dark ring round the pimento
tomato = mat("tom", "#D23A26", .25)
toast = mat("toast", "#D9A24E", .75)
grape = mat("grape", AMET, .25)
cheese_m = mat("cheese", "#EDC25A", .7); rind = mat("rind", "#B8743A", .7)
leaf = mat("leaf", "#6F8A2E", .7)
prawn_m, prawn_l = mat("prawn", "#E8552B", .6), mat("prawnl", "#F4A27A", .6)
spud, sauce, aioli = mat("spud", "#EDB94C", .7), mat("sauce", "#D23A26", .7), mat("aioli", "#FFF3DA", .6)
lemon = mat("lemon", "#F2CF4A", .6); pith = mat("pith", "#FFF3D2", .7)

# The tapas: a few big simple forms each, with room between them so every piece reads on its own.
def food_bravas(P):
    disc(P, (0, 0, 0.06), 0.27, 0.03, sauce, verts=24)
    for (x, y, r) in ((-0.13, 0.08, 20), (0.06, 0.14, 50), (0.15, -0.06, 10), (-0.05, -0.13, 70), (-0.17, -0.09, 35)):
        o = box((x, y, 0.12), (0.068, 0.068, 0.058), spud, rot=(0.15, 0.1, math.radians(r)), bevel=0.35, parent=P)
        o.modifiers[0].segments = 3
    uvsphere((0.0, 0.0, 0.15), 0.1, aioli, (1, 1, .55), P, 16)

def food_toast(P):
    for (x, y, rot) in ((-0.13, 0.1, 15), (0.13, -0.08, -20)):
        o = box((x, y, 0.1), (0.16, 0.12, 0.04), toast, rot=(0, 0, math.radians(rot)), bevel=0.25, parent=P); o.modifiers[0].segments = 2
        o = box((x, y, 0.145), (0.13, 0.095, 0.014), tomato, rot=(0, 0, math.radians(rot)), bevel=0.3, parent=P); o.modifiers[0].segments = 2
        uvsphere((x + 0.03, y - 0.01, 0.168), 0.04, leaf, (1.7, .8, .35), P, 10)

def food_olives(P):
    # Three olives, each its pimento in a dark ring, as the Mezze olive; the middle one on its pick.
    for i, (x, y, rot) in enumerate(((-0.16, 0.06, -55), (0.14, 0.1, -125), (0.01, -0.12, -80))):
        a = math.radians(rot); ax = (math.cos(a), math.sin(a), 0)
        o = uvsphere((x, y, 0.15), 0.115, olive_g, (1.25, 0.92, 0.92), P, 24); o.rotation_euler.z = a
        tip = (x + 0.135 * ax[0], y + 0.135 * ax[1], 0.15)
        disc(P, tip, 0.05, 0.02, olive_d, ax, 16)
        disc(P, (tip[0] + 0.006 * ax[0], tip[1] + 0.006 * ax[1], 0.15), 0.034, 0.02, red, ax, 16)
    limb_local(P, (-0.06, -0.24, 0.12), (0.13, 0.03, 0.44), 0.014, stick_m, 8)

def food_grapes(P):
    pts = [(-0.15, 0.0), (0.0, 0.0), (0.15, 0.0), (-0.075, 0.12), (0.075, 0.12), (0.0, 0.23), (-0.075, -0.12), (0.075, -0.12), (0.0, -0.23)]
    for (x, y) in pts:
        uvsphere((x, y - 0.02, 0.135 + (0.025 if abs(x) < 0.1 and abs(y) < 0.14 else 0)), 0.072, grape, parent=P, seg=14)
    sphere((0.2, 0.19, 0.12), 0.09, leaf, 2, (1.3, 0.75, 0.2), parent=P)
    limb_local(P, (0.0, 0.2, 0.19), (0.1, 0.3, 0.2), 0.012, stick_m, 6)

def food_cheese(P):
    for (x, y, rot) in ((-0.14, 0.08, 20), (0.16, -0.06, -160)):
        bpy.ops.mesh.primitive_cylinder_add(vertices=3, radius=0.21, depth=0.1, location=(x, y, 0.11))
        o = bpy.context.object; o.rotation_euler.z = math.radians(rot); put(o, cheese_m, True, P); o.scale = (1.0, 0.8, 1)
        mod = o.modifiers.new("b", "BEVEL"); mod.width = 0.012; mod.segments = 1
    for (x, y) in ((0.02, -0.2), (0.1, 0.19)):
        uvsphere((x, y, 0.14), 0.07, tomato, parent=P, seg=16)

def tube(P, centres, radii, mats, bands=lambda k: 0, M=10, squash=1.0, caps=True):
    """A smooth tube along a path: centres and radii per ring, its faces' materials picked by ring (bands), so a form
    can carry the logos' crisp colour cuts (a prawn's segments, a vine leaf's folds, an oil swirl)."""
    bm = bmesh.new(); rings = []
    K = len(centres) - 1
    for k, (c, r) in enumerate(zip(centres, radii)):
        c = Vector(c)
        t = (Vector(centres[min(k + 1, K)]) - Vector(centres[max(k - 1, 0)])).normalized()
        up = Vector((0, 0, 1)) if abs(t.z) < 0.9 else Vector((1, 0, 0))
        n1 = up.cross(t).normalized(); n2 = t.cross(n1)
        rings.append([bm.verts.new(c + r * (math.cos(j / M * math.tau) * n1 + squash * math.sin(j / M * math.tau) * n2)) for j in range(M)])
    for k in range(K):
        for j in range(M):
            f = bm.faces.new((rings[k][j], rings[k][(j + 1) % M], rings[k + 1][(j + 1) % M], rings[k + 1][j]))
            f.material_index = bands(k); f.smooth = True
    if caps:
        for ring in (rings[0], rings[-1]):
            f = bm.faces.new(ring); f.material_index = 0; f.smooth = True
    bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
    me = bpy.data.meshes.new("tube"); bm.to_mesh(me); bm.free()
    o = bpy.data.objects.new("tube", me); bpy.context.collection.objects.link(o); o.parent = P
    for m in mats: me.materials.append(m)
    return o

def prawn(P, cx, cy, rz):
    """One prawn: a smooth tapering curl, banded in two colours like the logos' crisp cuts, with its tail."""
    K = 14; cs, rs = [], []
    for k in range(K + 1):
        u = k / K; a = u * math.pi * 1.15 + math.radians(rz)
        cs.append((cx + 0.12 * math.cos(a), cy + 0.1 * math.sin(a), 0.12 + 0.03 * u)); rs.append(0.06 * (1 - 0.6 * u) + 0.012)
    tube(P, cs, rs, (prawn_m, prawn_l), lambda k: (k // 2) % 2, squash=0.85)
    a = math.pi * 1.15 + math.radians(rz)
    sphere((cx + 0.13 * math.cos(a), cy + 0.11 * math.sin(a), 0.16), 0.04, prawn_m, 2, (1.5, .55, .35), parent=P,
           rot=(0, 0, a + math.pi / 2))

def food_prawns(P):
    prawn(P, -0.13, 0.04, 100); prawn(P, 0.12, -0.04, 100)
    disc(P, (0.16, 0.2, 0.085), 0.085, 0.03, lemon, verts=20)
    disc(P, (0.16, 0.2, 0.102), 0.062, 0.006, pith, verts=20)

hummus_m, oil, paprika = mat("hummus", "#D8B271", .7), mat("oil", "#A8962E", .6), mat("paprika", "#B8321F", .7)
pita, pita_d = mat("pita", "#D99A48", .7), mat("pitad", "#B97A3A", .7)
vine, vine_d, yog = mat("vine", "#5E7330", .7), mat("vined", "#46581F", .7), mat("yog", "#FFF3DA", .6)

HR = 0.33  # the hummus's radius: it fills most of the well (0.38)
def mound(r):
    """The hummus's top at a radius: a full dome, a raised ring where the spoon turned, and a hollow for the oil."""
    if r >= HR: return 0.055
    u = r / HR
    return 0.055 + 0.085 * (1 - u * u) ** 0.5 + 0.018 * math.sin(u * math.pi) - 0.035 * max(0.0, 1 - r / 0.11) ** 2

def food_hummus(P):
    """Hummus filling the plate: a spoon's swirl of oil running out from a pool in its hollow, a dusting of paprika,
    and a big wedge of pita standing at the back."""
    prof = [(0.0, mound(0.0))] + [(r, mound(r)) for r in (0.03, 0.06, 0.09, 0.12, 0.16, 0.2, 0.24, 0.28, 0.31, 0.325)] + [(HR, 0.055), (0.0, 0.055)]
    bm = bmesh.new()
    vs = [bm.verts.new((r, 0, z)) for r, z in prof]
    es = [bm.edges.new((vs[i], vs[i + 1])) for i in range(len(vs) - 1)]
    bmesh.ops.spin(bm, geom=vs + es, cent=(0, 0, 0), axis=(0, 0, 1), angle=math.tau, steps=36)
    bmesh.ops.remove_doubles(bm, verts=bm.verts, dist=1e-4); bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
    me = bpy.data.meshes.new("hummus"); bm.to_mesh(me); bm.free()
    o = bpy.data.objects.new("hummus", me); bpy.context.collection.objects.link(o); o.parent = P
    me.materials.append(hummus_m)
    for p in me.polygons: p.use_smooth = True
    disc(P, (0, 0, 0.128), 0.088, 0.012, oil, verts=24)
    # The swirl: a ribbon of oil from the pool, one and a half turns out over the dome.
    cs, rs = [], []
    for k in range(41):
        u = k / 40; a = u * math.tau * 1.5; r = 0.09 + 0.19 * u
        cs.append((r * math.cos(a), r * math.sin(a), mound(r) + 0.006)); rs.append(0.026 * (1 - 0.45 * u))
    tube(P, cs, rs, (oil,), M=8, squash=0.35)
    # A dusting of paprika: small flecks over the dome, more where the swirl is.
    import random as _r
    rnd = _r.Random(11)
    for k in range(22):
        a = rnd.uniform(0, math.tau); r = rnd.uniform(0.12, 0.29)
        x, y = r * math.cos(a), r * math.sin(a)
        uvsphere((x, y, mound(r) + 0.006), rnd.uniform(0.011, 0.017), paprika, (1, 1, .4), P, 8)
    # The pita: a big wedge tucked into the back of the hummus, its point out over the rim, and a smaller one.
    for (x, y, rz, tilt, rad) in ((-0.12, 0.3, 75, 16, 0.2), (0.17, 0.27, 120, 14, 0.15)):
        bpy.ops.mesh.primitive_cylinder_add(vertices=3, radius=rad, depth=0.028, location=(x, y, 0.15))
        w = bpy.context.object; w.rotation_euler = (math.radians(tilt), 0, math.radians(rz)); put(w, pita, True, P)
        mod = w.modifiers.new("b", "BEVEL"); mod.width = 0.012; mod.segments = 2

def dolma(P, at, d, L=0.34, R=0.074):
    """One stuffed vine leaf: an elongated parcel with rounded ends and the ridges where the leaf wraps over itself,
    the ridges in the leaf's darker green, as the logos' crisp cuts."""
    K = 24; cs, rs = [], []
    for k in range(K + 1):
        u = k / K - 0.5
        end = math.sqrt(max(0.0, 1 - (2 * u) ** 8))
        ridge = max(0.0, math.cos(u * math.pi * 7)) ** 10
        cs.append(tuple(Vector(at) + d * (u * L))); rs.append((R * end) * (1 + 0.09 * ridge) + 0.004)
    bands = lambda k: 1 if max(0.0, math.cos((k / K - 0.5) * math.pi * 7)) ** 10 > 0.5 else 0
    tube(P, cs, rs, (vine, vine_d), bands, M=14, squash=0.9)

def food_dolmas(P):
    """Dolmas: three big vine-leaf parcels laid side by side, a little apart, and a wedge of lemon."""
    d = Vector((1, 0.12, 0)).normalized()
    for y in (0.16, 0.0, -0.16): dolma(P, (-0.04 + y * 0.25, y, 0.125), d, L=0.38, R=0.072)
    # The lemon wedge: a half moon standing on its cut, its pale flesh to the camera and its rind round the curve.
    for m, r, h in ((lemon, 0.12, 0.07), (pith, 0.1, 0.078)):
        bm = bmesh.new()
        bmesh.ops.create_cone(bm, cap_ends=True, segments=24, radius1=r, radius2=r, depth=h)
        g = bm.verts[:] + bm.edges[:] + bm.faces[:]
        cut = bmesh.ops.bisect_plane(bm, geom=g, plane_co=(0, 0, 0), plane_no=(0, 1, 0), clear_inner=True)
        bmesh.ops.holes_fill(bm, edges=[e for e in cut["geom_cut"] if isinstance(e, bmesh.types.BMEdge)])
        bmesh.ops.recalc_face_normals(bm, faces=bm.faces)
        me = bpy.data.meshes.new("lemon"); bm.to_mesh(me); bm.free()
        o = bpy.data.objects.new("lemon", me); bpy.context.collection.objects.link(o); o.parent = P
        me.materials.append(m)
        for p in me.polygons: p.use_smooth = abs(p.normal.z) < 0.5 and abs(p.normal.y) < 0.9
        o.location = (0.25, -0.24, 0.055); o.rotation_euler = (math.radians(90), 0, math.radians(-30))

FOODS = {"bravas": food_bravas, "toast": food_toast, "olives": food_olives, "grapes": food_grapes, "cheese": food_cheese, "prawns": food_prawns,
         "hummus": food_hummus, "dolmas": food_dolmas}  # the robot carries the first six; the lower page has all

# ---------- what the files carry ----------
def triangles(objs, dg):
    """Every triangle of the objects, evaluated (modifiers applied) in world space, as three corners of (position,
    normal, sRGB colour, roughness byte). The roughness byte is the material's roughness x200, at most 254, or 255
    for a glowing material: what robot.bin stores and robot.js's shader reads. An object with no material is an
    error, never a placeholder colour."""
    for o in objs:
        if not o.data.materials: raise ValueError("%s has no material" % o.name)
        ev = o.evaluated_get(dg)
        me = ev.to_mesh()
        # Smooth across gentle bends, crisp where a form turns a corner: a bevelled box keeps flat faces with rounded
        # edges, instead of smooth normals bending its whole face.
        if hasattr(me, "set_sharp_from_angle"): me.set_sharp_from_angle(angle=math.radians(46))
        me.calc_loop_triangles()
        mw = ev.matrix_world; nm = mw.to_3x3().inverted().transposed()
        mats = [json.loads(m["mz"]) for m in o.data.materials]
        corner = me.corner_normals
        for lt in me.loop_triangles:
            mm = mats[min(lt.material_index, len(mats) - 1)]
            c = mm["c"].lstrip("#"); rgb = tuple(int(c[i:i + 2], 16) for i in (0, 2, 4))
            rough = 255 if mm["e"] else min(254, round(mm["r"] * 200))
            yield [(mw @ me.vertices[lt.vertices[k]].co, (nm @ (corner[li].vector if lt.use_smooth else lt.normal)).normalized(), rgb, rough)
                   for k, li in enumerate(lt.loops)]
        ev.to_mesh_clear()

