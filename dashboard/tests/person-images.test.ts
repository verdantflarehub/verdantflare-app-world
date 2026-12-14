import test from 'node:test'
import assert from 'node:assert/strict'
import { personImages } from '../src/platform/person-images.ts'
test('only design references from the selected person version, in manifest order',()=>{
  const files = ['portrait.PNG','sheet.jpeg','pose.webp','model.svg','motion.mp4','extra.jpg'].map((path,i)=>({path,role:i===5?'thumbnail':'reference'}))
  assert.deepEqual(personImages({asset_type:'character-image',files}),files.slice(0,3))
  assert.deepEqual(personImages({asset_type:'scene',files}),[])
})
