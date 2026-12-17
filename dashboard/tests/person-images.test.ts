import test from 'node:test'
import assert from 'node:assert/strict'
import { personImages } from '../src/platform/person-images.ts'
test('only design references from the selected person version, in manifest order',()=>{
  const files = ['portrait.PNG','sheet.jpeg','pose.webp','model.svg','motion.mp4','extra.jpg'].map((path,i)=>({path,role:i===5?'thumbnail':'reference'}))
  assert.deepEqual(personImages({asset_type:'character-image',files}),files.slice(0,3))
  assert.deepEqual(personImages({asset_type:'character',files}),files.slice(0,3))
  assert.deepEqual(personImages({asset_type:'scene',files}),[])
})

import { personNotes, identitySections } from '../src/platform/person-images.ts'
test('only explicit identity text in the same asset accompanies a portrait',()=>{
  const files = [{role:'identity_notes',path:'人物设定.txt'}, {role:'review',path:'review.md'}, {role:'identity_notes',path:'notes.json'}]
  assert.deepEqual(personNotes({asset_type:'character-image',files}),files.slice(0,1))
  assert.deepEqual(personNotes({asset_type:'scene',files}),[])
  const text='基础形象\n\n发型\n长发\n\n\n新造型\n\n发型\n短发\n\n固定特征\n甲\n乙'
  assert.deepEqual(identitySections(text,'folder/新造型.png'),[{title:'新造型',fields:[{label:'发型',value:'短发'},{label:'固定特征',value:'甲\n乙'}]}])
  assert.equal(identitySections(text,'基础形象.png')[0].fields[0].value,'长发')
  assert.equal(identitySections(text,'other.png').length,2)
  assert.deepEqual(identitySections('普通说明','other.png'),[])
})

test('a text-only character opens the original identity notes without a placeholder gallery',()=>{
  const manifest={asset_type:'character',files:[{role:'identity_notes',path:'人物设定.txt'},{role:'review',path:'review.md'}]}
  assert.equal(personImages(manifest).length,0)
  assert.deepEqual(personNotes(manifest),manifest.files.slice(0,1))
  const [section]=identitySections('人物设定\n\n原始设定\n男主\n\n资料情况\n未附图片','')
  assert.deepEqual(section.fields,[{label:'原始设定',value:'男主'},{label:'资料情况',value:'未附图片'}])
})
