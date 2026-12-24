"""Partition the disposable static Interchange input. Original DB assets are read-only."""
from collections import defaultdict
import hashlib
import json
from pathlib import Path
import struct

import numpy as np


def read_glb(path):
    raw = path.read_bytes()
    magic, version, size, length, kind = struct.unpack_from("<4sIII4s", raw)
    if (magic, version, size, kind) != (b"glTF", 2, len(raw), b"JSON"):
        raise ValueError("Invalid GLB")
    doc = json.loads(raw[20:20+length])
    n, tag = struct.unpack_from("<I4s", raw, 20+length)
    if tag != b"BIN\0" or len(raw) != n+28+length or len(doc["buffers"]) != 1:
        raise ValueError("Expected embedded GLB")
    return doc, raw[28+length:]


def array(doc, blob, idx):
    acc = doc["accessors"][idx]
    view = doc["bufferViews"][acc["bufferView"]]
    if "sparse" in acc or view.get("buffer", 0) or "extensions" in view:
        raise ValueError("Unsupported static partition input")
    dtype = np.dtype({5120:"i1",5121:"u1",5122:"<i2",5123:"<u2",5125:"<u4",5126:"<f4"}[acc["componentType"]])
    k = {"SCALAR":1,"VEC2":2,"VEC3":3,"VEC4":4}[acc["type"]]
    return np.ndarray((acc["count"],k), dtype, blob, view.get("byteOffset",0)+acc.get("byteOffset",0),
                      (view.get("byteStride",dtype.itemsize*k),dtype.itemsize))


def components(pos, faces):
    # Join exact position seams for classification only. Never weld the actual vertices.
    _, ids = np.unique(pos, axis=0, return_inverse=True)
    ids = ids.reshape(-1)
    parent = list(range(len(pos)))
    def root(i):
        while i != parent[i]:
            parent[i] = parent[parent[i]]
            i = parent[i]
        return i
    for i,j,k in ids[faces].tolist():
        a,b,c = root(i),root(j),root(k)
        parent[a] = parent[b] = parent[c] = min(a,b,c)
    groups = defaultdict(list)
    for n,i in enumerate(ids[faces[:,0]].tolist()):
        groups[root(i)].append(n)
    return groups.values()


def partition_scene(source, dest, rooms):
    doc, raw = read_glb(source)
    if (len(doc["nodes"]) != 1 or len(doc["meshes"]) != 1 or doc["nodes"][0].get("mesh") != 0
            or set(doc["nodes"][0])-{"mesh","name","extras"} or doc.get("animations") or doc.get("skins")):
        raise ValueError("Room partition requires one baked static mesh")
    data = bytearray(raw)
    src = doc["meshes"][0]["primitives"]
    batches = defaultdict(lambda:defaultdict(list))
    count = shared = 0
    arrays = []
    for i,p in enumerate(src):
        if p.get("mode",4)!=4 or "targets" in p or "extensions" in p or "indices" not in p:
            raise ValueError("Expected indexed static triangles")
        attrs = {k:array(doc,raw,a) for k,a in p["attributes"].items()}
        pos = attrs["POSITION"]
        faces = array(doc,raw,p["indices"]).reshape(-1,3)
        arrays.append((attrs,faces))
        for component in components(pos,faces):
            count += 1
            points = pos[faces[component].reshape(-1)]
            lo,hi = points.min(0),points.max(0)
            x,y,z = (hi+lo)*.5
            # A single spanning slab must stay separate: cutting it creates extra triangles.
            zone = next((n for n,(a,b,c,d) in enumerate(rooms)
                         if a <= lo[0]+.015 and b <= lo[2]+.015 and c >= hi[0]-.015 and d >= hi[2]-.015), None)
            if zone is None:
                shared += 1
                zone = ("boundary", tuple(n for n,(a,b,c,d) in enumerate(rooms)
                                          if a<=hi[0] and b<=hi[2] and c>=lo[0] and d>=lo[2]))
            # Keep architectural layers and object materials separate, cluster small fittings locally.
            cell = (int(np.floor(x/2.5)),int(np.floor(z/2.5))) if max(hi-lo)<1.8 else ("body",count)
            batches[zone,p.get("material"),cell][i].extend(component)
    if len(batches)>384:
        raise ValueError(f"Room split produced {len(batches)} groups; revise zones")

    def append(values, template):
        data.extend(b"\0"*(-len(data)%4))
        view = dict(buffer=0, byteOffset=len(data), byteLength=values.nbytes)
        data.extend(values.tobytes())
        a = dict(doc["accessors"][template],bufferView=len(doc["bufferViews"]),count=len(values),byteOffset=0)
        for op in ("min","max"):
            if op in a:
                a[op] = getattr(values,op)(axis=0).tolist()
        doc["bufferViews"].append(view)
        doc["accessors"].append(a)
        return len(doc["accessors"])-1

    doc["nodes"][0].pop("mesh")
    doc["nodes"][0]["children"] = list(range(1,len(batches)+1))
    doc["meshes"] = []
    checks = []
    for j,parts in enumerate(batches.values()):
        label = f"StagePart_{j:03d}"
        out = []
        for i,indices in parts.items():
            attrs,faces = arrays[i]
            vertices, inverse = np.unique(faces[indices].reshape(-1),return_inverse=True)
            prim = dict(src[i],attributes={k:append(v[vertices],src[i]["attributes"][k]) for k,v in attrs.items()},
                        indices=append(inverse.astype(faces.dtype).reshape(-1,1),src[i]["indices"]))
            out.append(prim)
            checks.append((i,indices))
        doc["meshes"].append(dict(name=label,primitives=out))
        doc["nodes"].append(dict(mesh=j,name=label))
    data.extend(b"\0"*(-len(data)%4))
    doc["buffers"][0]["byteLength"] = len(data)
    for key, prefix in (("textures","VFTexture"),("images","VFImage")):
        for number,entry in enumerate(doc.get(key,[])):
            entry["name"] = f"{prefix}_{number:06d}"
    head = json.dumps(doc,separators=(",",":")).encode()
    head += b" "*(-len(head)%4)
    dest.write_bytes(struct.pack("<4sIII4s",b"glTF",2,28+len(head)+len(data),len(head),b"JSON")
                     +head+struct.pack("<I4s",len(data),b"BIN\0")+data)
    check, blob = read_glb(dest)
    seen = [np.zeros(len(f),np.int32) for _,f in arrays]
    digest = hashlib.sha256()
    if any(check.get(k)!=doc.get(k) for k in ("textures","materials","images","samplers")) or blob[:len(raw)]!=raw:
        raise ValueError("Material or lightmap texture indices changed")
    emitted = [p for m in check["meshes"] for p in m["primitives"]]
    for (i,indices),p in zip(checks,emitted,strict=True):
        np.add.at(seen[i],indices,1)
        attrs,faces = arrays[i]
        idx = array(check,blob,p["indices"]).reshape(-1)
        if p.get("material")!=src[i].get("material") or p["attributes"].keys()!=attrs.keys():
            raise ValueError("Material or UV channel changed")
        for k,v in attrs.items():
            expected = v[faces[indices].reshape(-1)].tobytes()
            if array(check,blob,p["attributes"][k])[idx].tobytes()!=expected:
                raise ValueError(f"Changed vertex stream {k}")
            digest.update(expected)
    if not all(np.all(a==1) for a in seen):
        raise ValueError("Triangle loss or duplication")
    return dict(groups=len(batches),components=count,boundary_components=shared,triangles=sum(map(len,seen)),
                attributes=sorted({k for attrs,_ in arrays for k in attrs}),corner_sha256=digest.hexdigest())
